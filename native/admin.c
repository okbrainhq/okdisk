/* native/admin.c - the non-pool admin API of linux/server/admin.go on okdiskctl, for one fixture.
 *
 * Routes (Go names in brackets): GET /api/status [apiStatus], GET /api/insights [apiInsights],
 * POST /api/stores [apiRegister], POST /api/stores/remove [apiRemoveStore], POST /api/dirs
 * [apiMkdir, replicated only], POST /api/check|repair|rebalance|cleanup/plan|cleanup/apply|
 * recovery/rebuild|recovery/promote [submitJob], GET /api/recovery/candidates, POST
 * /api/recovery/discard, GET /api/jobs, GET /api/jobs/ID, POST /api/jobs/ID/cancel, GET
 * /admin/bin, GET /admin/bin/ID/browse, POST /admin/bin/restore|purge|empty; plus GET /api/events
 * (native only: maintenance job updates as server-sent events). /api/listener, /api/share and
 * /api/pools... answer 501 not_implemented here (no LAN listener; shared directories are
 * pool.c's). Store and candidate paths are confined to the fixture (see README). */
#include "app.h"
#ifdef NATIVE_HAVE_POOL
#include "existing.h"
#include "pool_api.h"
#endif

#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <math.h>
#include <sqlite3.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/random.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#define MAX_JOB_HISTORY 100                 /* Go MaxJobHistory */
#define MAX_JSON_BODY (64 * 1024)           /* Go MaxJSONBody */
#define JOB_OUT_MAX (OK_MAX_BYTES - 65536)  /* a job's result must fit one GET /api/jobs/ID reply */
#define SYNC_OUT_MAX (OK_MAX_BYTES - 65536) /* room for the /api/status envelope */
#define LIST_BUDGET (OK_MAX_BYTES - 65536)  /* GET /api/jobs: later results are omitted beyond it */
#define JOBS_FILE_MAX ((size_t)256 << 20)
#define MAX_SUBS 16
#define EVENT_MAX 4096 /* <= PIPE_BUF: one event is one atomic pipe write */
#define CANCEL_WAIT_MS 3000
#define RESERVED_PREFIX ".okdisk-pool/"

typedef struct mjob {
    char id[17], kind[24], state[12];
    double started_at, finished_at;
    int finished;
    char *params; /* raw JSON object */
    int has_progress, has_percent;
    char *phase, *detail;
    long long percent, current, total;
    double updated_at;
    char *result; /* raw JSON, NULL = null */
    char *error;  /* raw JSON object, NULL = null */
} mjob;

struct app_admin {
    pthread_mutex_t mu;
    pthread_cond_t idle; /* signalled when the running job finished */
    mjob *jobs[MAX_JOB_HISTORY];
    size_t njobs; /* oldest first */
    mjob *running;
    int cancelling, closed;
    int cancel_r, cancel_w; /* the running job's cancel pipe */
    char jobs_path[PATH_MAX];
    int subs[MAX_SUBS]; /* event stream pipes (write ends) */
    size_t nsubs;
};

typedef struct jrun {
    app *a;
    mjob *j;
    char cmd[32];
    char **args;
    size_t nargs;
} jrun;

/* ---- small helpers ------------------------------------------------------------------------- */

static char *dupn(const char *s, size_t n)
{
    char *d = malloc(n + 1);
    if (d) {
        memcpy(d, s, n);
        d[n] = '\0';
    }
    return d;
}

static int prefix(const char *s, const char *p)
{
    return strncmp(s, p, strlen(p)) == 0;
}

static int is_hex_lower(const char *s, size_t n)
{
    for (size_t i = 0; i < n; i++)
        if (!((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f'))) return 0;
    return 1;
}

/* ^[0-9a-f]{32}$ */
static int core_id_ok(const app_jv *v)
{
    return v && v->type == 's' && v->len == 32 && is_hex_lower(v->str, 32);
}

static void rand_hex(char *out, size_t bytes)
{
    unsigned char b[16];
    size_t got = 0;
    while (got < bytes) {
        ssize_t n = getrandom(b + got, bytes - got, 0);
        if (n < 0) {
            if (errno == EINTR) continue;
            /* never expected; fall back to time-derived bytes rather than fail the request */
            struct timespec ts;
            clock_gettime(CLOCK_MONOTONIC, &ts);
            for (; got < bytes; got++) b[got] = (unsigned char)(ts.tv_nsec >> (got % 4 * 8));
            break;
        }
        got += (size_t)n;
    }
    for (size_t i = 0; i < bytes; i++) snprintf(out + 2 * i, 3, "%02x", b[i]);
}

static int reply_buf(ok_response *res, int status, app_buf *b)
{
    int rc = b->failed ? -1 : app_json_n(res, status, b->p, b->len);
    app_buf_free(b);
    return rc;
}

/* 400 invalid_argument etc. with an extra member: {"cli":null,...} (Go writeCLIError for a
 * CheckArg failure) when cli_null. */
static int reply_err(ok_response *res, int status, const char *code, const char *msg, int cli_null)
{
    app_buf b = { 0 };
    app_buf_puts(&b, cli_null ? "{\"cli\":null,\"error\":" : "{\"error\":");
    app_buf_jstr(&b, code, strlen(code));
    app_buf_puts(&b, ",\"message\":");
    app_buf_jstr(&b, msg, strlen(msg));
    app_buf_puts(&b, "}");
    return reply_buf(res, status, &b);
}

static int bad_arg(ok_response *res, const char *msg)
{
    return app_error(res, 400, "invalid_argument", msg);
}

/* Go writeCLIError: status from the code, {"cli":payload,"error":code,"message":msg}. */
static int write_cli_error(ok_response *res, const app_cli_res *r)
{
    app_buf b = { 0 };
    app_buf_puts(&b, "{\"cli\":");
    if (r->obj) app_buf_put(&b, r->obj, r->obj_len);
    else app_buf_puts(&b, "null");
    app_buf_puts(&b, ",\"error\":");
    app_buf_jstr(&b, r->code, strlen(r->code));
    app_buf_puts(&b, ",\"message\":");
    app_buf_jstr(&b, r->msg, strlen(r->msg));
    app_buf_puts(&b, "}");
    return reply_buf(res, app_status_for_code(r->code), &b);
}

/* The catalog guard (app_catalog_check) before a change: 0 = go on; 1 = refused with the reply
 * set: 403 outside_fixture, or the status call's error in the endpoint's own error format. */
static int guard(app *a, ok_response *res, int (*cli_error)(ok_response *, const app_cli_res *))
{
    app_cli_res r;
    char why[PATH_MAX * 2 + 160];
    int rc = app_catalog_check(a, &r, why, sizeof why);
    if (rc > 0) app_error(res, 403, "outside_fixture", why);
    else if (rc < 0) cli_error(res, &r);
    app_cli_free(&r);
    return rc != 0;
}

/* Go CheckArg: NULL when acceptable, else the message (in buf). */
static const char *check_arg(const char *v, size_t n, const char *what, char *buf, size_t cap)
{
    const char *why = NULL;
    if (n == 0) why = "is required";
    else if (n > 4096) why = "is too long";
    else if (v[0] == '-') why = "must not start with '-'";
    else
        for (size_t i = 0; i < n && !why; i++)
            if ((unsigned char)v[i] < 0x20 || v[i] == 0x7f) why = "contains control characters";
    if (!why) return NULL;
    snprintf(buf, cap, "%s %s", what, why);
    return buf;
}

/* Go reqString: a non-empty string member, else 400 "KEY is required" (reply set, NULL). */
static const app_jv *req_string(const app_jv *body, const char *key, ok_response *res)
{
    const app_jv *v = app_json_get(body, key);
    if (v && v->type == 's' && v->len) return v;
    char m[96];
    snprintf(m, sizeof m, "%s is required", key);
    bad_arg(res, m);
    return NULL;
}

static const app_jv *req_core_id(const app_jv *body, const char *key, ok_response *res)
{
    const app_jv *v = req_string(body, key, res);
    if (!v) return NULL;
    if (core_id_ok(v)) return v;
    char m[96];
    snprintf(m, sizeof m, "%s must be a 32-character lowercase hex id", key);
    bad_arg(res, m);
    return NULL;
}

static int confirmed(const app_jv *body)
{
    const app_jv *c = app_json_get(body, "confirm");
    return c && c->type == 'b' && c->boolean;
}

/* Go ReadJSONBody: 0 with *out set (an object; {} for an allowed empty body), 1 with the reply
 * set, -1 on an internal error. */
static int read_body(const ok_request *req, ok_response *res, int allow_empty, app_jv **out)
{
    char ct[1024];
    size_t size = ok_req_body_size(req);
    int fd = ok_req_body_fd(req);
    *out = NULL;
    if (size == 0 || fd < 0) {
        if (!allow_empty) return app_error(res, 400, "invalid_json", "request body is required") ? -1 : 1;
        return (*out = app_json_parse_all("{}", 2)) ? 0 : -1;
    }
    if (size > MAX_JSON_BODY) return app_error(res, 413, "too_large", "JSON body too large") ? -1 : 1;
    int h = ok_req_header(req, "Content-Type", ct, sizeof ct);
    char *semi = h == OK_PARAM_OK ? strchr(ct, ';') : NULL;
    if (semi) *semi = '\0';
    size_t n = h == OK_PARAM_OK ? strlen(ct) : 0;
    while (n && (ct[n - 1] == ' ' || ct[n - 1] == '\t')) ct[--n] = '\0';
    for (size_t i = 0; i < n; i++)
        if (ct[i] >= 'A' && ct[i] <= 'Z') ct[i] = (char)(ct[i] - 'A' + 'a');
    if (h != OK_PARAM_OK || strcmp(ct, "application/json") != 0)
        return app_error(res, 415, "unsupported_media_type", "Content-Type must be application/json") ? -1 : 1;
    char *buf = malloc(size);
    if (!buf) return -1;
    size_t got = 0;
    while (got < size) {
        ssize_t r = pread(fd, buf + got, size - got, (off_t)got);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) break;
        got += (size_t)r;
    }
    if (got != size) {
        free(buf);
        return app_error(res, 400, "invalid_json", "truncated request body") ? -1 : 1;
    }
    app_jv *v = app_json_parse_all(buf, size);
    free(buf);
    if (!v || v->type != 'o') {
        app_json_free(v);
        return app_error(res, 400, "invalid_json", "request body must be a JSON object") ? -1 : 1;
    }
    *out = v;
    return 0;
}

/* Synchronous CLI call with the handler deadline. */
static int cli_sync(app *a, const char *cmd, const char *const *args, size_t nargs, app_cli_res *r)
{
    app_cli_opts o = { .timeout_ms = a->cli_timeout_ms, .out_max = SYNC_OUT_MAX, .cancel_fd = -1 };
    return app_cli(a, &o, cmd, args, nargs, r);
}

/* ---- jobs (linux/server/jobs.go) ------------------------------------------------------------ */

static void job_free(mjob *j)
{
    if (!j) return;
    free(j->params);
    free(j->phase);
    free(j->detail);
    free(j->result);
    free(j->error);
    free(j);
}

static void set_progress(mjob *j, const char *phase, const char *detail, int has_percent, long long percent,
                         double at)
{
    free(j->phase);
    free(j->detail);
    j->phase = strdup(phase ? phase : "");
    j->detail = detail && detail[0] ? strdup(detail) : NULL;
    j->has_progress = 1;
    j->has_percent = has_percent;
    j->percent = percent;
    j->current = j->total = 0;
    j->updated_at = at;
}

/* Unix seconds as Go's encoding/json writes a float64: the shortest text that reads back as the
 * same double (okdiskd's times carry 7 fractional digits; "%.6f" would lose the last one). */
static void put_time(app_buf *b, double t)
{
    char s[40];
    for (int prec = 15; prec <= 17; prec++) {
        snprintf(s, sizeof s, "%.*g", prec, t);
        if (strtod(s, NULL) == t) break;
    }
    app_buf_puts(b, s);
}

/* JobProgress: phase, detail (omitempty), percent (omitempty pointer), current, total
 * (omitempty), updated_at. */
static void progress_json(app_buf *b, const mjob *j)
{
    app_buf_puts(b, "{\"phase\":");
    app_buf_jstr(b, j->phase ? j->phase : "", j->phase ? strlen(j->phase) : 0);
    if (j->detail && j->detail[0]) {
        app_buf_puts(b, ",\"detail\":");
        app_buf_jstr(b, j->detail, strlen(j->detail));
    }
    if (j->has_percent) app_buf_printf(b, ",\"percent\":%lld", j->percent);
    if (j->current) app_buf_printf(b, ",\"current\":%lld", j->current);
    if (j->total) app_buf_printf(b, ",\"total\":%lld", j->total);
    app_buf_puts(b, ",\"updated_at\":");
    put_time(b, j->updated_at);
    app_buf_puts(b, "}");
}

/* Job: id, kind, params, state, started_at, finished_at, progress (omitempty), result, error.
 * full = 0 replaces the result by null and adds "result_omitted":true (list budget). */
static void job_json(app_buf *b, const mjob *j, int full)
{
    app_buf_puts(b, "{\"id\":");
    app_buf_jstr(b, j->id, strlen(j->id));
    app_buf_puts(b, ",\"kind\":");
    app_buf_jstr(b, j->kind, strlen(j->kind));
    app_buf_puts(b, ",\"params\":");
    app_buf_puts(b, j->params ? j->params : "{}");
    app_buf_puts(b, ",\"state\":");
    app_buf_jstr(b, j->state, strlen(j->state));
    app_buf_puts(b, ",\"started_at\":");
    put_time(b, j->started_at);
    app_buf_puts(b, ",\"finished_at\":");
    if (j->finished) put_time(b, j->finished_at);
    else app_buf_puts(b, "null");
    if (j->has_progress) {
        app_buf_puts(b, ",\"progress\":");
        progress_json(b, j);
    }
    app_buf_puts(b, ",\"result\":");
    app_buf_puts(b, full && j->result ? j->result : "null");
    app_buf_puts(b, ",\"error\":");
    app_buf_puts(b, j->error ? j->error : "null");
    if (!full && j->result) app_buf_puts(b, ",\"result_omitted\":true");
    app_buf_puts(b, "}");
}

/* Atomically and durably replace the history file (oldest first, as Go): temporary file written
 * as .tmp-XXXXXX (okdiskd's AtomicWrite convention) and fsynced, renamed over jobs.json, parent
 * directory fsynced. 0, or -1 (with a message on stderr) when the history may not be on disk;
 * callers do not go on as if it were. */
static int persist_locked(app_admin *ad)
{
    app_buf b = { 0 };
    char tmp[PATH_MAX], dir[PATH_MAX];
    const char *what = "cannot encode";
    int fd = -1, err = 0;
    app_buf_puts(&b, "[");
    for (size_t i = 0; i < ad->njobs; i++) {
        if (i) app_buf_puts(&b, ",");
        job_json(&b, ad->jobs[i], 1);
    }
    app_buf_puts(&b, "]");
    if (b.failed || snprintf(dir, sizeof dir, "%s", ad->jobs_path) >= (int)sizeof dir) goto fail;
    char *slash = strrchr(dir, '/');
    if (!slash) goto fail;
    if (slash == dir) dir[1] = '\0';
    else *slash = '\0';
    if (snprintf(tmp, sizeof tmp, "%s/.tmp-XXXXXX", strcmp(dir, "/") ? dir : "") >= (int)sizeof tmp) goto fail;
    what = "cannot write";
    fd = mkostemp(tmp, O_CLOEXEC);
    if (fd < 0) goto fail_errno;
    if (fchmod(fd, 0600) != 0) goto fail_tmp;
    size_t off = 0;
    while (off < b.len) {
        ssize_t w = write(fd, b.p + off, b.len - off);
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) {
            if (w == 0) errno = EIO;
            goto fail_tmp;
        }
        off += (size_t)w;
    }
    if (fsync(fd) != 0) goto fail_tmp;
    if (close(fd) != 0) {
        fd = -1;
        goto fail_tmp;
    }
    fd = -1;
    what = "cannot rename";
    if (rename(tmp, ad->jobs_path) != 0) goto fail_tmp;
    what = "cannot fsync the directory of";
    fd = open(dir, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0 || fsync(fd) != 0) goto fail_errno;
    close(fd);
    app_buf_free(&b);
    return 0;
fail_tmp:
    err = errno;
    if (fd >= 0) close(fd);
    fd = -1;
    unlink(tmp);
    errno = err;
fail_errno:
    err = errno;
fail:
    if (fd >= 0) close(fd);
    fprintf(stderr, "okdisk-native: error: %s the job history %s%s%s\n", what, ad->jobs_path, err ? ": " : "",
            err ? strerror(err) : "");
    app_buf_free(&b);
    return -1;
}

/* Event: a compact job (no params, result or error payload) that always fits one atomic pipe
 * write (EVENT_MAX). 0, or -1 if it cannot be built. */
static int event_text(app_buf *b, const mjob *j)
{
    char code[64] = "";
    if (j->error) {
        app_jv *e = app_json_parse_all(j->error, strlen(j->error));
        const app_jv *c = app_json_get(e, "error");
        if (c && c->type == 's') snprintf(code, sizeof code, "%.*s", (int)c->len, c->str);
        app_json_free(e);
    }
    app_buf_puts(b, "event: job\ndata: {\"id\":");
    app_buf_jstr(b, j->id, strlen(j->id));
    app_buf_puts(b, ",\"kind\":");
    app_buf_jstr(b, j->kind, strlen(j->kind));
    app_buf_puts(b, ",\"state\":");
    app_buf_jstr(b, j->state, strlen(j->state));
    app_buf_puts(b, ",\"started_at\":");
    put_time(b, j->started_at);
    app_buf_puts(b, ",\"finished_at\":");
    if (j->finished) put_time(b, j->finished_at);
    else app_buf_puts(b, "null");
    if (j->has_progress) {
        app_buf_puts(b, ",\"progress\":");
        progress_json(b, j);
    }
    app_buf_puts(b, ",\"error\":");
    if (code[0]) app_buf_jstr(b, code, strlen(code));
    else app_buf_puts(b, "null");
    app_buf_puts(b, "}\n\n");
    return b->failed || b->len > EVENT_MAX ? -1 : 0;
}

/* Send the event to every subscriber. Subscribers that are gone or too slow (full pipe) are
 * dropped: their write end is closed, so their stream ends. */
static void broadcast_locked(app_admin *ad, const mjob *j)
{
    app_buf b = { 0 };
    if (!ad->nsubs || event_text(&b, j) != 0) {
        app_buf_free(&b);
        return;
    }
    for (size_t i = 0; i < ad->nsubs;) {
        ssize_t w = write(ad->subs[i], b.p, b.len);
        if (w == (ssize_t)b.len) {
            i++;
            continue;
        }
        close(ad->subs[i]);
        ad->subs[i] = ad->subs[--ad->nsubs];
    }
    app_buf_free(&b);
}

/* Progress fields from a parsed object, as Go unmarshals JobProgress (any type mismatch drops the
 * whole update). 0 or -1. */
static int parse_progress(const app_jv *o, mjob *p)
{
    const app_jv *v;
    memset(p, 0, sizeof *p);
    if (!o || o->type != 'o') return -1;
    if ((v = app_json_get(o, "phase")) && v->type != 'n') {
        if (v->type != 's' || memchr(v->str, 0, v->len)) return -1;
        p->phase = v->str;
    }
    if ((v = app_json_get(o, "detail")) && v->type != 'n') {
        if (v->type != 's' || memchr(v->str, 0, v->len)) return -1;
        p->detail = v->str;
    }
    if ((v = app_json_get(o, "percent")) && v->type != 'n') {
        if (!app_json_int(v, &p->percent)) return -1;
        p->has_percent = 1;
    }
    if ((v = app_json_get(o, "current")) && v->type != 'n' && !app_json_int(v, &p->current)) return -1;
    if ((v = app_json_get(o, "total")) && v->type != 'n' && !app_json_int(v, &p->total)) return -1;
    return 0;
}

static void on_progress(void *ctx, const char *json, size_t len)
{
    jrun *jr = ctx;
    app_admin *ad = jr->a->admin;
    app_jv *o = app_json_parse_all(json, len);
    mjob p;
    if (parse_progress(o, &p) == 0) {
        pthread_mutex_lock(&ad->mu);
        if (!strcmp(jr->j->state, "running") && !ad->cancelling) {
            set_progress(jr->j, p.phase, p.detail, p.has_percent, p.percent, app_now());
            jr->j->current = p.current;
            jr->j->total = p.total;
            broadcast_locked(ad, jr->j);
        }
        pthread_mutex_unlock(&ad->mu);
    }
    app_json_free(o);
}

static void *job_main(void *arg)
{
    jrun *jr = arg;
    app *a = jr->a;
    app_admin *ad = a->admin;
    mjob *j = jr->j;
    app_cli_res r;
    app_cli_opts o = { .timeout_ms = a->maint_timeout_ms, .out_max = JOB_OUT_MAX, .cancel_fd = -1,
                       .on_progress = on_progress, .ctx = jr };

    pthread_mutex_lock(&ad->mu);
    o.cancel_fd = ad->cancel_r;
    pthread_mutex_unlock(&ad->mu);
    char why[PATH_MAX * 2 + 160];
    int confined = app_catalog_check(a, &r, why, sizeof why);
    if (confined == 0) {
        app_cli_free(&r);
        app_cli(a, &o, jr->cmd, (const char *const *)jr->args, jr->nargs, &r);
    } else if (confined > 0) { /* never run: fail with outside_fixture (no CLI payload) */
        app_cli_free(&r);
        snprintf(r.code, sizeof r.code, "outside_fixture");
        r.msg = strdup(why);
    } /* else: the status call failed; its error is the job's */

    pthread_mutex_lock(&ad->mu);
    j->finished = 1;
    j->finished_at = app_now();
    /* A cancel only wins when the CLI did not complete: once it exited 0 with its result the
     * change is committed, and reporting "cancelled" would hide it (Go's JobManager does). */
    int late_cancel = ad->cancelling && r.ok;
    if (ad->cancelling && !r.ok) {
        snprintf(j->state, sizeof j->state, "cancelled");
        free(j->error);
        j->error = strdup("{\"error\":\"cancelled\",\"message\":\"operation was cancelled\"}");
        set_progress(j, "Cancelled", "Operation was cancelled", 0, 0, j->finished_at);
    } else if (!r.ok) {
        app_buf b = { 0 };
        snprintf(j->state, sizeof j->state, "failed");
        app_buf_puts(&b, "{\"error\":");
        app_buf_jstr(&b, r.code, strlen(r.code));
        app_buf_puts(&b, ",\"message\":");
        app_buf_jstr(&b, r.msg ? r.msg : r.code, strlen(r.msg ? r.msg : r.code));
        app_buf_puts(&b, ",\"payload\":");
        if (r.obj) app_buf_put(&b, r.obj, r.obj_len);
        else app_buf_puts(&b, "null");
        app_buf_puts(&b, "}");
        free(j->error);
        j->error = b.failed ? strdup("{\"error\":\"internal_error\",\"message\":\"out of memory\"}") : b.p;
        if (b.failed) app_buf_free(&b);
    } else {
        /* after a late cancel the progress says "Cancelling": not what happened */
        char *phase = !late_cancel && j->phase && j->phase[0] ? strdup(j->phase) : strdup("Completed");
        char *detail = late_cancel ? strdup("Finished before the cancel took effect")
                       : j->detail ? strdup(j->detail) : NULL;
        snprintf(j->state, sizeof j->state, "succeeded");
        j->result = dupn(r.obj, r.obj_len);
        set_progress(j, phase, detail, 1, 100, j->finished_at);
        free(phase);
        free(detail);
    }
    if (ad->running == j) {
        ad->running = NULL;
        ad->cancelling = 0;
        close(ad->cancel_r);
        close(ad->cancel_w);
        ad->cancel_r = ad->cancel_w = -1;
    }
    /* The CLI's work is done and cannot be undone: a failed save is reported on stderr, the
     * outcome stays served from memory and is written by the next successful save (every new
     * job needs one before it starts, see submit). */
    (void)persist_locked(ad);
    broadcast_locked(ad, j);
    pthread_cond_broadcast(&ad->idle);
    pthread_mutex_unlock(&ad->mu);

    app_cli_free(&r);
    for (size_t i = 0; i < jr->nargs; i++) free(jr->args[i]);
    free(jr->args);
    free(jr);
    return NULL;
}

static int reply_busy(ok_response *res, app_admin *ad, const char *msg)
{
    app_buf b = { 0 };
    app_buf_puts(&b, "{\"error\":\"busy\",\"message\":");
    app_buf_jstr(&b, msg, strlen(msg));
    if (ad->running) {
        app_buf_puts(&b, ",\"running_job\":");
        app_buf_jstr(&b, ad->running->id, strlen(ad->running->id));
    }
    app_buf_puts(&b, "}");
    return reply_buf(res, 409, &b);
}

/* Go submitJob: 202 with the job, 409 busy, 503 shutting_down. params is a JSON object. */
static int submit(app *a, ok_response *res, const char *kind, const char *params, const char *cmd,
                  const char *const *args, size_t nargs)
{
    app_admin *ad = a->admin;
    int rc, p[2];
    pthread_attr_t attr;
    pthread_t t;
    jrun *jr = calloc(1, sizeof *jr);
    mjob *j = calloc(1, sizeof *j);
    if (!jr || !j || !(jr->args = calloc(nargs + 1, sizeof *jr->args)) || !(j->params = strdup(params))) goto oom;
    for (size_t i = 0; i < nargs; i++)
        if (!(jr->args[jr->nargs++] = strdup(args[i]))) goto oom;
    /* Busy and closed come first (as Go), then the catalog guard; busy and closed are checked again
     * below, under the lock, before the job starts. */
    pthread_mutex_lock(&ad->mu);
    rc = ad->closed ? app_error(res, 503, "shutting_down", "the service is shutting down")
         : ad->running ? reply_busy(res, ad, "another maintenance operation is running")
                       : 1;
    pthread_mutex_unlock(&ad->mu);
    if (rc != 1) goto drop;
    {
        app_cli_res r;
        char why[PATH_MAX * 2 + 160];
        int c = app_catalog_check(a, &r, why, sizeof why);
        app_cli_free(&r);
        /* A store outside the fixture: refused now. If status itself failed (say, locked), the job
         * is accepted as in Go and job_main checks again before running anything. */
        if (c > 0) {
            rc = app_error(res, 403, "outside_fixture", why);
            goto drop;
        }
    }
    jr->a = a;
    jr->j = j;
    snprintf(jr->cmd, sizeof jr->cmd, "%s", cmd);
    snprintf(j->kind, sizeof j->kind, "%s", kind);
    snprintf(j->state, sizeof j->state, "running");
    rand_hex(j->id, 8);
    j->started_at = app_now();
    set_progress(j, "Starting", "Starting operation", 1, 0, j->started_at);

    pthread_mutex_lock(&ad->mu);
    if (ad->closed) {
        pthread_mutex_unlock(&ad->mu);
        rc = app_error(res, 503, "shutting_down", "the service is shutting down");
        goto drop;
    }
    if (ad->running) {
        rc = reply_busy(res, ad, "another maintenance operation is running");
        pthread_mutex_unlock(&ad->mu);
        goto drop;
    }
    if (pipe2(p, O_CLOEXEC | O_NONBLOCK) != 0) {
        pthread_mutex_unlock(&ad->mu);
        rc = app_error(res, 500, "internal_error", "cannot create the cancel pipe");
        goto drop;
    }
    pthread_attr_init(&attr);
    pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
    ad->cancel_r = p[0];
    ad->cancel_w = p[1];
    ad->running = j;
    ad->cancelling = 0;
    /* The job is on disk before it runs; the oldest entry is only freed once that save worked. */
    mjob *evicted = NULL;
    if (ad->njobs == MAX_JOB_HISTORY) {
        evicted = ad->jobs[0];
        memmove(ad->jobs, ad->jobs + 1, (MAX_JOB_HISTORY - 1) * sizeof ad->jobs[0]);
        ad->njobs--;
    }
    ad->jobs[ad->njobs++] = j;
    const char *start_err = persist_locked(ad) != 0 ? "cannot save the job history"
                            : pthread_create(&t, &attr, job_main, jr) != 0 ? "cannot start the operation"
                                                                           : NULL;
    pthread_attr_destroy(&attr);
    if (start_err) {
        ad->jobs[--ad->njobs] = NULL;
        if (evicted) {
            memmove(ad->jobs + 1, ad->jobs, ad->njobs * sizeof ad->jobs[0]);
            ad->jobs[0] = evicted;
            ad->njobs++;
        }
        ad->running = NULL;
        close(p[0]);
        close(p[1]);
        ad->cancel_r = ad->cancel_w = -1;
        /* the file may already list the job as running: put back the history as it was (if this
         * fails too, a restart reports the job as interrupted, which is what happened) */
        (void)persist_locked(ad);
        pthread_mutex_unlock(&ad->mu);
        rc = app_error(res, 500, "internal_error", start_err);
        goto drop;
    }
    job_free(evicted);
    broadcast_locked(ad, j);
    app_buf b = { 0 };
    job_json(&b, j, 1);
    pthread_mutex_unlock(&ad->mu);
    return reply_buf(res, 202, &b);
oom:
    rc = -1;
drop:
    if (jr) {
        for (size_t i = 0; i < jr->nargs; i++) free(jr->args[i]);
        free(jr->args);
    }
    free(jr);
    job_free(j);
    return rc;
}

static mjob *find_locked(app_admin *ad, const char *id)
{
    for (size_t i = 0; i < ad->njobs; i++)
        if (!strcmp(ad->jobs[i]->id, id)) return ad->jobs[i];
    return NULL;
}

static int api_cancel(app *a, ok_response *res, const char *id)
{
    app_admin *ad = a->admin;
    pthread_mutex_lock(&ad->mu);
    mjob *j = find_locked(ad, id);
    if (!j) {
        pthread_mutex_unlock(&ad->mu);
        return app_error(res, 404, "not_found", "operation not found");
    }
    if (ad->running != j || strcmp(j->state, "running") != 0 || ad->cancel_w < 0) {
        pthread_mutex_unlock(&ad->mu);
        return app_error(res, 409, "conflict", "operation is not running");
    }
    ad->cancelling = 1;
    set_progress(j, "Cancelling", "Stopping operation\xe2\x80\xa6", 0, 0, app_now());
    (void)!write(ad->cancel_w, "x", 1);
    broadcast_locked(ad, j);
    app_buf b = { 0 };
    job_json(&b, j, 1);
    pthread_mutex_unlock(&ad->mu);
    return reply_buf(res, 200, &b);
}

static int api_jobs(app *a, ok_response *res)
{
    app_admin *ad = a->admin;
    app_buf b = { 0 };
    pthread_mutex_lock(&ad->mu);
    app_buf_puts(&b, "{\"jobs\":[");
    for (size_t k = ad->njobs; k-- > 0;) {
        size_t mark = b.len;
        if (k != ad->njobs - 1) app_buf_puts(&b, ",");
        job_json(&b, ad->jobs[k], 1);
        if (!b.failed && b.len > LIST_BUDGET) { /* keep the reply within one OkCore body */
            b.len = mark;
            b.p[b.len] = '\0';
            if (k != ad->njobs - 1) app_buf_puts(&b, ",");
            job_json(&b, ad->jobs[k], 0);
        }
    }
    app_buf_puts(&b, "],\"running\":");
    if (ad->running) app_buf_jstr(&b, ad->running->id, strlen(ad->running->id));
    else app_buf_puts(&b, "null");
    app_buf_puts(&b, ",\"running_job\":");
    if (ad->running) job_json(&b, ad->running, 1);
    else app_buf_puts(&b, "null");
    app_buf_puts(&b, "}");
    pthread_mutex_unlock(&ad->mu);
    return reply_buf(res, 200, &b);
}

static int api_job(app *a, ok_response *res, const char *id)
{
    app_admin *ad = a->admin;
    pthread_mutex_lock(&ad->mu);
    mjob *j = find_locked(ad, id);
    if (!j) {
        pthread_mutex_unlock(&ad->mu);
        return app_error(res, 404, "not_found", "not_found");
    }
    app_buf b = { 0 };
    job_json(&b, j, 1);
    pthread_mutex_unlock(&ad->mu);
    return reply_buf(res, 200, &b);
}

/* GET /api/events: text/event-stream of maintenance job updates (native only). The first event is
 * the running job, or "event: idle". */
static int api_events(app *a, ok_response *res)
{
    app_admin *ad = a->admin;
    int p[2];
    pthread_mutex_lock(&ad->mu);
    if (ad->closed) {
        pthread_mutex_unlock(&ad->mu);
        return app_error(res, 503, "shutting_down", "the service is shutting down");
    }
    if (ad->nsubs == MAX_SUBS) {
        pthread_mutex_unlock(&ad->mu);
        return app_error(res, 503, "busy", "too many event streams");
    }
    if (pipe2(p, O_CLOEXEC) != 0) {
        pthread_mutex_unlock(&ad->mu);
        return -1;
    }
    fcntl(p[1], F_SETFL, O_NONBLOCK);
    static const char hello[] = "retry: 2000\n\n";
    if (write(p[1], hello, sizeof hello - 1) != (ssize_t)(sizeof hello - 1)) goto fail;
    if (ok_res_sse(res, p[0]) != 0) goto fail;
    app_buf b = { 0 };
    if (ad->running) {
        if (event_text(&b, ad->running) != 0) b.len = 0;
    } else {
        app_buf_puts(&b, "event: idle\ndata: null\n\n");
    }
    if (!b.failed && b.len && write(p[1], b.p, b.len) == (ssize_t)b.len) ad->subs[ad->nsubs++] = p[1];
    else close(p[1]); /* the stream ends at once; the client reconnects */
    app_buf_free(&b);
    pthread_mutex_unlock(&ad->mu);
    close(p[0]); /* ok_res_sse holds its own duplicate */
    return 0;
fail:
    pthread_mutex_unlock(&ad->mu);
    close(p[0]);
    close(p[1]);
    return -1;
}

/* ---- load / lifecycle ------------------------------------------------------------------------ */

static char *raw_or_null(const app_jv *v)
{
    return v && v->type != 'n' ? dupn(v->raw, v->raw_len) : NULL;
}

/* A JSON number as a finite double (Go float64). */
static int num(const app_jv *v, double *out)
{
    char tmp[64], *end;
    if (!v || v->type != 'd' || v->raw_len >= sizeof tmp) return 0;
    memcpy(tmp, v->raw, v->raw_len);
    tmp[v->raw_len] = '\0';
    errno = 0;
    double d = strtod(tmp, &end);
    if (*end || errno == ERANGE || !isfinite(d)) return 0;
    *out = d;
    return 1;
}

/* string member that fits cap with its NUL and holds no NUL; absent or null when opt. */
static int str_member(const app_jv *e, const char *key, char *dst, size_t cap, int opt)
{
    const app_jv *v = app_json_get(e, key);
    if (!v || v->type == 'n') return opt ? (dst[0] = '\0', 1) : 0;
    if (v->type != 's' || v->len >= cap || memchr(v->str, 0, v->len)) return 0;
    memcpy(dst, v->str, v->len + 1);
    return 1;
}

/* One saved Job, checked as strictly as Go's json.Unmarshal into Job (plus what this daemon needs:
 * a 16-digit lowercase hex id, kind and state that fit). NULL when it cannot be kept as it is. */
static mjob *load_job(const app_jv *e)
{
    const app_jv *id = app_json_get(e, "id"), *params = app_json_get(e, "params"),
                 *pr = app_json_get(e, "progress"), *fin = app_json_get(e, "finished_at"),
                 *st = app_json_get(e, "started_at"), *res = app_json_get(e, "result"),
                 *err = app_json_get(e, "error");
    if (e->type != 'o' || !id || id->type != 's' || id->len != 16 || !is_hex_lower(id->str, 16)) return NULL;
    if (params && params->type != 'o' && params->type != 'n') return NULL;
    if (err && err->type != 'o' && err->type != 'n') return NULL;
    if (pr && pr->type != 'o' && pr->type != 'n') return NULL;
    mjob *j = calloc(1, sizeof *j);
    if (!j) return NULL;
    memcpy(j->id, id->str, 17);
    if (!str_member(e, "kind", j->kind, sizeof j->kind, 0) || !str_member(e, "state", j->state, sizeof j->state, 0))
        goto bad;
    if (st && st->type != 'n' && !num(st, &j->started_at)) goto bad;
    if (fin && fin->type != 'n') {
        if (!num(fin, &j->finished_at)) goto bad;
        j->finished = 1;
    }
    if (pr && pr->type == 'o') {
        mjob p;
        const app_jv *up = app_json_get(pr, "updated_at");
        double at = 0;
        if (parse_progress(pr, &p) != 0 || (up && up->type != 'n' && !num(up, &at))) goto bad;
        set_progress(j, p.phase, p.detail, p.has_percent, p.percent, at);
        j->current = p.current;
        j->total = p.total;
        if (!j->phase || (p.detail && p.detail[0] && !j->detail)) goto bad;
    }
    j->params = params && params->type == 'o' ? dupn(params->raw, params->raw_len) : strdup("{}");
    j->result = raw_or_null(res);
    j->error = raw_or_null(err);
    if (!j->params || (res && res->type != 'n' && !j->result) || (err && err->type != 'n' && !j->error)) goto bad;
    return j;
bad:
    job_free(j);
    return NULL;
}

/* ROOT/native/jobs.json (or SERVICE/jobs.json). Missing: empty history. Anything else that cannot
 * be read whole and kept entry for entry fails closed (-1, file left untouched): the history is
 * rewritten on every job, so going on without it would replace it. Like Go, only the newest
 * MaxJobHistory entries are kept, and a job saved as running is failed as interrupted and the
 * file rewritten (durably, else -1). */
static int load_jobs(app_admin *ad)
{
    struct stat st;
    char *buf = NULL;
    app_jv *doc = NULL;
    const char *why = NULL;
    int changed = 0, rc = -1, err = 0;
    int fd = open(ad->jobs_path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) {
        if (errno == ENOENT) return 0;
        err = errno;
        why = "cannot open";
        goto out;
    }
    if (fstat(fd, &st) != 0) {
        err = errno;
        why = "cannot stat";
        goto out;
    }
    if (!S_ISREG(st.st_mode)) {
        why = "not a regular file:";
        goto out;
    }
    if ((size_t)st.st_size > JOBS_FILE_MAX) {
        why = "too large:";
        goto out;
    }
    if (!(buf = malloc((size_t)st.st_size + 1))) {
        err = ENOMEM;
        why = "cannot read";
        goto out;
    }
    size_t got = 0;
    for (;;) { /* to EOF: a file that changes size while read is not taken */
        ssize_t r = read(fd, buf + got, (size_t)st.st_size + 1 - got);
        if (r < 0 && errno == EINTR) continue;
        if (r < 0) {
            err = errno;
            why = "cannot read";
            goto out;
        }
        if (r == 0 || (got += (size_t)r) > (size_t)st.st_size) break;
    }
    if (got != (size_t)st.st_size) {
        why = "changed size while read:";
        goto out;
    }
    doc = app_json_parse_all(buf, got);
    if (!doc || doc->type != 'a') {
        why = "not a JSON array of jobs:";
        goto out;
    }
    size_t skip = doc->count > MAX_JOB_HISTORY ? doc->count - MAX_JOB_HISTORY : 0, idx = 0;
    for (const app_jv *e = doc->child; e; e = e->next, idx++) {
        mjob *j = load_job(e); /* every entry is checked, also those Go's cap drops */
        if (!j) {
            why = "holds an entry this daemon cannot keep:";
            goto out;
        }
        if (idx < skip) {
            job_free(j);
            continue;
        }
        for (size_t i = 0; i < ad->njobs; i++)
            if (!strcmp(ad->jobs[i]->id, j->id)) {
                job_free(j);
                why = "holds the same job id twice:";
                goto out;
            }
        if (!strcmp(j->state, "running")) {
            snprintf(j->state, sizeof j->state, "failed");
            j->finished = 1;
            j->finished_at = app_now();
            free(j->error);
            j->error = strdup("{\"error\":\"interrupted\",\"message\":\"daemon restarted while operation was running\"}");
            changed = 1;
            if (!j->error) {
                job_free(j);
                err = ENOMEM;
                why = "cannot load";
                goto out;
            }
        }
        ad->jobs[ad->njobs++] = j;
    }
    if (changed && persist_locked(ad) != 0) {
        why = "cannot record interrupted jobs in";
        goto out;
    }
    rc = 0;
out:
    if (rc != 0) {
        fprintf(stderr, "okdisk-native: error: job history %s %s%s%s (left as it is; move it away to start "
                        "without it)\n", why, ad->jobs_path, err ? ": " : "", err ? strerror(err) : "");
        for (size_t i = 0; i < ad->njobs; i++) job_free(ad->jobs[i]);
        ad->njobs = 0;
    }
    app_json_free(doc);
    free(buf);
    if (fd >= 0) close(fd);
    return rc;
}

int admin_init(app *a)
{
    app_admin *ad = calloc(1, sizeof *ad);
    if (!ad) return -1;
    pthread_mutex_init(&ad->mu, NULL);
    pthread_cond_init(&ad->idle, NULL);
    ad->cancel_r = ad->cancel_w = -1;
    if (snprintf(ad->jobs_path, sizeof ad->jobs_path, "%s/jobs.json", a->work) >= (int)sizeof ad->jobs_path) {
        free(ad);
        return -1;
    }
    if (load_jobs(ad) != 0) {
        pthread_cond_destroy(&ad->idle);
        pthread_mutex_destroy(&ad->mu);
        free(ad);
        return -1;
    }
    a->admin = ad;
    return 0;
}

static int wait_idle_locked(app_admin *ad, unsigned ms)
{
    struct timespec ts;
    clock_gettime(CLOCK_REALTIME, &ts);
    ts.tv_sec += ms / 1000;
    ts.tv_nsec += (long)(ms % 1000) * 1000000L;
    if (ts.tv_nsec >= 1000000000L) ts.tv_sec++, ts.tv_nsec -= 1000000000L;
    while (ad->running)
        if (pthread_cond_timedwait(&ad->idle, &ad->mu, &ts) != 0) break;
    return ad->running == NULL;
}

static void stop_locked(app_admin *ad)
{
    ad->closed = 1;
    for (size_t i = 0; i < ad->nsubs; i++) close(ad->subs[i]);
    ad->nsubs = 0;
}

void admin_stop(app *a)
{
    app_admin *ad = a->admin;
    if (!ad) return;
    pthread_mutex_lock(&ad->mu);
    stop_locked(ad);
    pthread_mutex_unlock(&ad->mu);
}

int admin_shutdown(app *a, unsigned grace_ms)
{
    app_admin *ad = a->admin;
    int forced = 0;
    if (!ad) return 0;
    pthread_mutex_lock(&ad->mu);
    stop_locked(ad);
    if (ad->running && !wait_idle_locked(ad, grace_ms)) {
        fprintf(stderr, "okdisk-native: terminating the running maintenance job before exit\n");
        forced = 1;
        if (ad->cancel_w >= 0) {
            ad->cancelling = 1;
            (void)!write(ad->cancel_w, "x", 1);
        }
        if (!wait_idle_locked(ad, CANCEL_WAIT_MS))
            fprintf(stderr, "okdisk-native: the maintenance job did not exit within 3 s after cancellation\n");
    }
    pthread_mutex_unlock(&ad->mu);
    return forced;
}

/* ---- status / insights ----------------------------------------------------------------------- */

/* The pool module serves this daemon's shared directories (main.c: fixture mode, or an existing
 * okdiskd directory whose pools.json it serves). Then status, insights, mkdir and the bin go
 * through pool_api.h exactly as admin.go goes through pools.go / pool_bin.go. */
static int pools_on(const app *a)
{
#ifdef NATIVE_HAVE_POOL
    return !a->existing || (a->xcfg && a->xcfg->pools_served);
#else
    (void)a;
    return 0;
#endif
}

/* Go groupStatus / groupInsights on the core object: "core":<grouped>; 0 when not done (no pool
 * module, or the module could not group: then the caller sends the core object as before). */
static int core_grouped(const app *a, app_buf *b, const app_cli_res *r, int insights)
{
#ifdef NATIVE_HAVE_POOL
    if (!r->ok || !r->obj || !pools_on(a)) return 0;
    char *g = insights ? pool_group_insights(r->obj, r->obj_len) : pool_group_status(r->obj, r->obj_len);
    if (!g) return 0;
    app_buf_puts(b, "\"core\":");
    app_buf_puts(b, g);
    free(g);
    return 1;
#else
    (void)a, (void)b, (void)r, (void)insights;
    return 0;
#endif
}

/* "core":<object> or "core_error":<payload or {"error","message"}> (no surrounding braces). */
static void core_member(app_buf *b, const app_cli_res *r)
{
    if (r->ok) {
        app_buf_puts(b, "\"core\":");
        app_buf_put(b, r->obj, r->obj_len);
        return;
    }
    app_buf_puts(b, "\"core_error\":");
    if (r->obj) {
        app_buf_put(b, r->obj, r->obj_len);
        return;
    }
    /* Go has no payload here and sends null; the pilot (and this daemon) say what happened. */
    app_buf_puts(b, "{\"error\":");
    app_buf_jstr(b, r->code, strlen(r->code));
    app_buf_puts(b, ",\"message\":");
    app_buf_jstr(b, r->msg, strlen(r->msg));
    app_buf_puts(b, "}");
}

/* Go's groupStatus always sets core.pool_members (the member directories of shared directories;
 * [] without any). Without a pool module this daemon adds the same [] when no directory carries a
 * reserved member name; otherwise the CLI's object is passed on unchanged. */
static int plain_catalog(const app_cli_res *r)
{
    const app_jv *dirs = app_json_get(r->doc, "dirs");
    if (!r->ok || app_json_get(r->doc, "pool_members") || !dirs || dirs->type != 'a') return 0;
    for (const app_jv *d = dirs->child; d; d = d->next) {
        const app_jv *name = app_json_get(d, "name");
        if (name && name->type == 's' && prefix(name->str, RESERVED_PREFIX)) return 0;
    }
    return 1;
}

static int api_status(app *a, ok_response *res)
{
    app_admin *ad = a->admin;
    app_cli_res r;
    struct stat st;
    app_buf b = { 0 };
    cli_sync(a, "status", NULL, 0, &r);
    int avail = stat(a->cli, &st) == 0 && S_ISREG(st.st_mode) && (st.st_mode & 0111);
    app_buf_puts(&b, "{");
    if (core_grouped(a, &b, &r, 0)) {
        /* member directories grouped under their pools, core.pool_members set */
    } else if (plain_catalog(&r)) {
        app_buf_puts(&b, "\"core\":");
        app_buf_put(&b, r.obj, r.obj_len - 1);
        app_buf_puts(&b, r.doc->count ? ",\"pool_members\":[]}" : "\"pool_members\":[]}");
    } else {
        core_member(&b, &r);
    }
    app_buf_puts(&b, ",\"service\":{\"cli\":");
    app_buf_jstr(&b, a->cli, strlen(a->cli));
    app_buf_printf(&b, ",\"cli_available\":%s", avail ? "true" : "false");
    /* listener, notice, share: net_service; pool_journal / pool_registry: the pool module
     * (net_wire.c app_service_status_json; Go Listener/Share.Status, Config.Notice, statusView). */
    app_buf_puts(&b, ",\"listener\":");
    app_service_status_json(a, 'l', &b);
    app_buf_puts(&b, ",\"notice\":");
    app_service_status_json(a, 'n', &b);
    app_buf_puts(&b, ",\"pool_journal\":");
    app_service_status_json(a, 'j', &b);
    app_buf_puts(&b, ",\"pool_registry\":");
    app_service_status_json(a, 'r', &b);
    app_buf_puts(&b, ",\"running_job\":");
    pthread_mutex_lock(&ad->mu);
    if (ad->running) app_buf_jstr(&b, ad->running->id, strlen(ad->running->id));
    else app_buf_puts(&b, "null");
    app_buf_puts(&b, ",\"running_job_info\":");
    if (ad->running) job_json(&b, ad->running, 1);
    else app_buf_puts(&b, "null");
    pthread_mutex_unlock(&ad->mu);
    app_buf_puts(&b, ",\"service_dir\":");
    app_buf_jstr(&b, a->work, strlen(a->work));
    app_buf_puts(&b, ",\"share\":");
    app_service_status_json(a, 's', &b);
    app_buf_puts(&b, ",\"state\":");
    app_buf_jstr(&b, a->state, strlen(a->state));
    app_buf_puts(&b, "}}");
    app_cli_free(&r);
    return reply_buf(res, 200, &b);
}

static int api_insights(app *a, ok_response *res)
{
    app_cli_res r;
    app_buf b = { 0 };
    cli_sync(a, "insights", NULL, 0, &r);
    app_buf_puts(&b, "{");
    if (!core_grouped(a, &b, &r, 1)) core_member(&b, &r);
    app_buf_puts(&b, "}");
    app_cli_free(&r);
    return reply_buf(res, 200, &b);
}

/* ---- stores and directories ------------------------------------------------------------------ */

static int outside(ok_response *res, const app *a, const char *what)
{
    char m[PATH_MAX + 128];
    snprintf(m, sizeof m, "%s must be an existing directory below %s (no symlinks, canonical form)", what,
             a->stores);
    return app_error(res, 403, "outside_fixture", m);
}

/* Reply with the CLI's object (200) or its error (writeCLIError). */
static int cli_reply(app *a, ok_response *res, const char *cmd, const char *const *args, size_t nargs)
{
    app_cli_res r;
    int rc = cli_sync(a, cmd, args, nargs, &r) == 0 ? app_json_n(res, 200, r.obj, r.obj_len)
                                                    : write_cli_error(res, &r);
    app_cli_free(&r);
    return rc;
}

/* A store path that does not exist (yet) but would be confined if it did: canonical form strictly
 * below ROOT/stores, its parent ROOT/stores or a confined existing directory below it, and nothing
 * at the path itself (lstat ENOENT). Go passes such a path to the core, whose exact error is the
 * answer (register: 400 invalid_path "store path does not exist"; rebuild: a job that fails with
 * "store path ... is not a directory"); so does this daemon. The core lstat()s the last component
 * and refuses a symlink or non-directory there, so a path made in between cannot lead outside. */
static int missing_store_path(const app *a, const char *p, size_t n)
{
    size_t sl = strlen(a->stores);
    struct stat st;
    if (n != strlen(p) || n <= sl + 1 || n >= PATH_MAX || memcmp(p, a->stores, sl) != 0 || p[sl] != '/') return 0;
    const char *last = strrchr(p, '/');
    size_t pl = (size_t)(last - p), ll = n - pl - 1;
    if (ll == 0 || (ll == 1 && last[1] == '.') || (ll == 2 && last[1] == '.' && last[2] == '.')) return 0;
    char parent[PATH_MAX];
    memcpy(parent, p, pl);
    parent[pl] = '\0';
    if (pl == sl ? !app_canonical_dir(parent) : !app_store_path_ok(a, parent, pl)) return 0;
    return lstat(p, &st) != 0 && errno == ENOENT;
}

static int api_register(app *a, ok_response *res, const app_jv *body)
{
    char m[128];
    const app_jv *p = req_string(body, "path", res);
    if (!p) return 0;
    if (p->str[0] != '/') return bad_arg(res, "store path must be absolute");
    if (check_arg(p->str, p->len, "path", m, sizeof m)) return reply_err(res, 400, "invalid_argument", m, 1);
    if (!app_store_path_ok(a, p->str, p->len) && !missing_store_path(a, p->str, p->len))
        return outside(res, a, "store path");
    if (guard(a, res, write_cli_error)) return 0;
    const char *args[] = { p->str };
    return cli_reply(a, res, "register", args, 1);
}

static int api_remove_store(app *a, ok_response *res, const app_jv *body)
{
    const app_jv *id = req_core_id(body, "id", res);
    if (!id) return 0;
    if (!confirmed(body))
        return app_error(res, 400, "confirmation_required", "set confirm: true to remove a store");
    if (guard(a, res, write_cli_error)) return 0;
    const char *args[] = { id->str };
    return cli_reply(a, res, "unregister", args, 1);
}

static int api_mkdir(app *a, ok_response *res, const app_jv *body)
{
    char m[128], rep[24];
    const app_jv *mode = app_json_get(body, "mode"), *stores = app_json_get(body, "stores");
    long long n;
    /* Go createMode */
    if (!mode || mode->type == 'n') {
        if (stores) return bad_arg(res, "stores can only be chosen with \"mode\": \"shared\"");
    } else if (mode->type == 's' && mode->len == 6 && !strcmp(mode->str, "shared")) {
        const app_jv *r = app_json_get(body, "replicas");
        if (r && r->type != 'n' && (!app_json_int(r, &n) || n != 1))
            return bad_arg(res, "a shared directory keeps one copy: leave replicas out or set it to 1");
        return app_error(res, 501, "not_implemented",
                         "shared directories are not available in this native build (no pool module)");
    } else if (mode->type == 's' && mode->len == 10 && !strcmp(mode->str, "replicated")) {
        if (stores) return bad_arg(res, "stores can only be chosen with \"mode\": \"shared\"");
    } else {
        return bad_arg(res, "mode must be \"replicated\" or \"shared\"");
    }
    const app_jv *name = req_string(body, "name", res);
    if (!name) return 0;
    if (check_arg(name->str, name->len, "name", m, sizeof m)) return reply_err(res, 400, "invalid_argument", m, 1);
    if (prefix(name->str, RESERVED_PREFIX))
        return bad_arg(res, "directory names starting with \"" RESERVED_PREFIX
                            "\" are reserved for shared directories");
#ifdef NATIVE_HAVE_POOL
    /* Go checkPlainDirName: the name of a live shared directory is taken (409 exists) */
    if (pools_on(a)) {
        int pc = pool_check_plain_dir_name(name->str, res);
        if (pc) return pc < 0 ? -1 : 0;
    }
#endif
    if (!app_json_int(app_json_get(body, "replicas"), &n) || n < 1 || n > 64)
        return bad_arg(res, "replicas must be an integer 1-64");
    snprintf(rep, sizeof rep, "%lld", n);
    if (guard(a, res, write_cli_error)) return 0;
    const char *args[] = { name->str, rep };
    return cli_reply(a, res, "mkdir", args, 2);
}

/* ---- maintenance ---------------------------------------------------------------------------- */

static int api_repair(app *a, ok_response *res, const app_jv *body)
{
    const app_jv *d = req_core_id(body, "dir", res);
    if (!d) return 0;
    app_buf p = { 0 };
    app_buf_puts(&p, "{\"dir\":");
    app_buf_jstr(&p, d->str, d->len);
    app_buf_puts(&p, "}");
    const char *args[] = { d->str };
    int rc = p.failed ? -1 : submit(a, res, "repair", p.p, "repair", args, 1);
    app_buf_free(&p);
    return rc;
}

static int api_rebalance(app *a, ok_response *res, const app_jv *body)
{
    const app_jv *d = req_core_id(body, "dir", res), *o, *nw;
    if (!d || !(o = req_string(body, "old_store", res)) || !(nw = req_string(body, "new_store", res))) return 0;
    if (!core_id_ok(o) || !core_id_ok(nw)) return bad_arg(res, "invalid store id");
    if (!strcmp(o->str, nw->str)) return bad_arg(res, "old and new store must differ");
    app_buf p = { 0 };
    app_buf_puts(&p, "{\"dir\":");
    app_buf_jstr(&p, d->str, d->len);
    app_buf_puts(&p, ",\"new_store\":");
    app_buf_jstr(&p, nw->str, nw->len);
    app_buf_puts(&p, ",\"old_store\":");
    app_buf_jstr(&p, o->str, o->len);
    app_buf_puts(&p, "}");
    const char *args[] = { d->str, o->str, nw->str };
    int rc = p.failed ? -1 : submit(a, res, "rebalance", p.p, "rebalance", args, 3);
    app_buf_free(&p);
    return rc;
}

static int api_cleanup_apply(app *a, ok_response *res, const app_jv *body)
{
    const app_jv *plan = req_core_id(body, "plan_id", res);
    if (!plan) return 0;
    if (!confirmed(body))
        return app_error(res, 400, "confirmation_required", "set confirm: true to apply a cleanup plan");
    app_buf p = { 0 };
    app_buf_puts(&p, "{\"plan_id\":");
    app_buf_jstr(&p, plan->str, plan->len);
    app_buf_puts(&p, "}");
    const char *args[] = { plan->str };
    int rc = p.failed ? -1 : submit(a, res, "cleanup-apply", p.p, "cleanup-apply", args, 1);
    app_buf_free(&p);
    return rc;
}

/* ^cand-[0-9TZ-]+-[0-9a-f]{8}\.db$ */
static int cand_name_ok(const char *s, size_t n)
{
    if (n < 18 || n != strlen(s) || memcmp(s, "cand-", 5) != 0 || memcmp(s + n - 3, ".db", 3) != 0 ||
        s[n - 12] != '-' || !is_hex_lower(s + n - 11, 8))
        return 0;
    for (size_t i = 5; i < n - 12; i++)
        if (!((s[i] >= '0' && s[i] <= '9') || s[i] == 'T' || s[i] == 'Z' || s[i] == '-')) return 0;
    return 1;
}

static int api_rebuild(app *a, ok_response *res, const app_jv *body)
{
    const app_jv *sp = app_json_get(body, "store_paths");
    char m[128], name[64], stamp[32], hex[9], cand[PATH_MAX];
    const char *args[65];
    if (!sp || sp->type != 'a' || sp->count == 0 || sp->count > 64)
        return bad_arg(res, "store_paths must be a non-empty list");
    size_t n = 0;
    for (const app_jv *e = sp->child; e; e = e->next) {
        if (e->type != 's' || e->str[0] != '/') return bad_arg(res, "store paths must be absolute");
        if (check_arg(e->str, e->len, "store path", m, sizeof m))
            return reply_err(res, 400, "invalid_argument", m, 1);
        if (!app_store_path_ok(a, e->str, e->len) && !missing_store_path(a, e->str, e->len))
            return outside(res, a, "store path");
        args[1 + n++] = e->str;
    }
    time_t now = time(NULL);
    struct tm tm;
    gmtime_r(&now, &tm);
    strftime(stamp, sizeof stamp, "%Y%m%dT%H%M%SZ", &tm);
    rand_hex(hex, 4);
    snprintf(name, sizeof name, "cand-%s-%s.db", stamp, hex);
    if (snprintf(cand, sizeof cand, "%s/%s", a->candidates, name) >= (int)sizeof cand) return -1;
    args[0] = cand;
    app_buf p = { 0 };
    app_buf_puts(&p, "{\"candidate\":");
    app_buf_jstr(&p, name, strlen(name));
    app_buf_puts(&p, ",\"store_paths\":[");
    for (size_t i = 0; i < n; i++) {
        if (i) app_buf_puts(&p, ",");
        app_buf_jstr(&p, args[1 + i], strlen(args[1 + i]));
    }
    app_buf_puts(&p, "]}");
    int rc = p.failed ? -1 : submit(a, res, "rebuild", p.p, "rebuild", args, n + 1);
    app_buf_free(&p);
    return rc;
}

/* Go candidatePath: 400 for a bad name, 404 unless a regular file (symlinks are not followed). */
static int candidate_path(app *a, ok_response *res, const app_jv *v, char *out, size_t cap)
{
    struct stat st;
    if (!v || v->type != 's' || !cand_name_ok(v->str, v->len)) {
        bad_arg(res, "invalid candidate name");
        return -1;
    }
    if (snprintf(out, cap, "%s/%s", a->candidates, v->str) >= (int)cap || lstat(out, &st) != 0 ||
        !S_ISREG(st.st_mode)) {
        app_error(res, 404, "not_found", "candidate not found");
        return -1;
    }
    return 0;
}

static int api_promote(app *a, ok_response *res, const app_jv *body)
{
    char path[PATH_MAX];
    const app_jv *c = app_json_get(body, "candidate"), *conf = app_json_get(body, "confirm");
    if (candidate_path(a, res, c, path, sizeof path) != 0) return 0;
    if (!conf || conf->type != 's' || strcmp(conf->str, "PROMOTE") != 0 || conf->len != 7)
        return app_error(res, 400, "confirmation_required", "type \"PROMOTE\" to confirm");
    app_buf p = { 0 };
    app_buf_puts(&p, "{\"candidate\":");
    app_buf_jstr(&p, c->str, c->len);
    app_buf_puts(&p, "}");
    const char *args[] = { path };
    int rc = p.failed ? -1 : submit(a, res, "promote", p.p, "promote", args, 1);
    app_buf_free(&p);
    return rc;
}

static int api_discard(app *a, ok_response *res, const app_jv *body)
{
    app_admin *ad = a->admin;
    char path[PATH_MAX];
    int rc;
    pthread_mutex_lock(&ad->mu);
    if (ad->closed) {
        rc = app_error(res, 503, "shutting_down", "the service is shutting down");
    } else if (ad->running) {
        rc = reply_busy(res, ad, "cannot discard a candidate while a maintenance operation is running");
    } else if (candidate_path(a, res, app_json_get(body, "candidate"), path, sizeof path) != 0) {
        rc = 0;
    } else if (unlink(path) != 0) {
        rc = app_error(res, 500, "io_error", strerror(errno));
    } else {
        rc = app_json(res, 200, "{\"ok\":true}");
    }
    pthread_mutex_unlock(&ad->mu);
    return rc;
}

/* Go inspectCandidateMeta, read-only. */
static void candidate_meta(app_buf *b, const char *path)
{
    sqlite3 *db = NULL;
    sqlite3_stmt *st = NULL;
    app_buf states = { 0 };
    long long stores = 0, dirs = 0;
    int ok = 0, nstates = 0;
    char *catalog = NULL;
    int has_complete = 0, complete = 0, has_rebuilt = 0;
    long long rebuilt = 0;

    int flags = SQLITE_OPEN_READONLY;
#ifdef SQLITE_OPEN_NOFOLLOW
    flags |= SQLITE_OPEN_NOFOLLOW;
#endif
    if (sqlite3_open_v2(path, &db, flags, NULL) != SQLITE_OK) goto out;
    sqlite3_busy_timeout(db, 1000);
    sqlite3_exec(db, "PRAGMA query_only = ON;", NULL, NULL, NULL);
    if (sqlite3_prepare_v2(db,
                           "SELECT key, value FROM meta WHERE key IN "
                           "('catalog_id','kind','rebuild_complete','rebuilt_at')",
                           -1, &st, NULL) != SQLITE_OK)
        goto out;
    int rc;
    while ((rc = sqlite3_step(st)) == SQLITE_ROW) {
        const char *k = (const char *)sqlite3_column_text(st, 0), *v = (const char *)sqlite3_column_text(st, 1);
        if (!k || !v) continue;
        if (!strcmp(k, "catalog_id")) {
            free(catalog);
            catalog = strdup(v);
        } else if (!strcmp(k, "rebuild_complete")) {
            has_complete = 1;
            complete = !strcmp(v, "1");
        } else if (!strcmp(k, "rebuilt_at")) {
            char *end;
            errno = 0;
            long long t = strtoll(v, &end, 10);
            has_rebuilt = !errno && *v && !*end && t > 0;
            rebuilt = t;
        }
    }
    sqlite3_finalize(st);
    st = NULL;
    if (rc != SQLITE_DONE) goto out;
    if (sqlite3_prepare_v2(db, "SELECT COUNT(*) FROM stores", -1, &st, NULL) != SQLITE_OK ||
        sqlite3_step(st) != SQLITE_ROW)
        goto out;
    stores = sqlite3_column_int64(st, 0);
    sqlite3_finalize(st);
    st = NULL;
    if (sqlite3_prepare_v2(db, "SELECT state, COUNT(*) FROM dirs GROUP BY state ORDER BY state", -1, &st, NULL) !=
        SQLITE_OK)
        goto out;
    app_buf_puts(&states, "{");
    while ((rc = sqlite3_step(st)) == SQLITE_ROW) {
        const char *k = (const char *)sqlite3_column_text(st, 0);
        long long c = sqlite3_column_int64(st, 1);
        if (!k) k = "unknown";
        app_buf_puts(&states, nstates++ ? "," : "");
        app_buf_jstr(&states, k, strlen(k));
        app_buf_printf(&states, ":%lld", c);
        dirs += c;
    }
    app_buf_puts(&states, "}");
    if (rc != SQLITE_DONE) goto out;
    ok = 1;
out:
    if (st) sqlite3_finalize(st);
    if (db) sqlite3_close(db);
    /* sorted keys: catalog_id, complete, dir_count, dir_states, (modified, name,) readable,
     * rebuilt_at, (size,) store_count - the caller interleaves modified, name and size. */
    if (ok && catalog) {
        app_buf_puts(b, "\"catalog_id\":");
        app_buf_jstr(b, catalog, strlen(catalog));
        app_buf_puts(b, ",");
    }
    if (ok && has_complete) app_buf_printf(b, "\"complete\":%s,", complete ? "true" : "false");
    app_buf_printf(b, "\"dir_count\":%lld,", ok ? dirs : 0);
    if (ok && nstates) {
        app_buf_puts(b, "\"dir_states\":");
        app_buf_put(b, states.p, states.len);
        app_buf_puts(b, ",");
    }
    app_buf_puts(b, "\x01"); /* placeholder for modified/name */
    app_buf_printf(b, "\"readable\":%s", ok ? "true" : "false");
    if (ok && has_rebuilt) app_buf_printf(b, ",\"rebuilt_at\":%lld", rebuilt);
    app_buf_puts(b, "\x02"); /* placeholder for size */
    app_buf_printf(b, ",\"store_count\":%lld", ok ? stores : 0);
    free(catalog);
    app_buf_free(&states);
}

static int cmp_desc(const void *x, const void *y)
{
    return strcmp(*(char *const *)y, *(char *const *)x);
}

static int api_candidates(app *a, ok_response *res)
{
    DIR *d = opendir(a->candidates);
    char **names = NULL;
    size_t n = 0, cap = 0;
    struct dirent *e;
    if (!d) return app_error(res, 500, "io_error", strerror(errno));
    while ((e = readdir(d))) {
        if (!cand_name_ok(e->d_name, strlen(e->d_name))) continue;
        if (n == cap) {
            char **nn = realloc(names, (cap = cap ? cap * 2 : 16) * sizeof *names);
            if (!nn) break;
            names = nn;
        }
        if (!(names[n] = strdup(e->d_name))) break;
        n++;
    }
    closedir(d);
    qsort(names, n, sizeof *names, cmp_desc);
    app_buf b = { 0 };
    app_buf_puts(&b, "{\"candidates\":[");
    int first = 1;
    for (size_t i = 0; i < n; i++) {
        char full[PATH_MAX], when[32];
        struct stat st;
        struct tm tm;
        if (snprintf(full, sizeof full, "%s/%s", a->candidates, names[i]) >= (int)sizeof full ||
            lstat(full, &st) != 0 || !S_ISREG(st.st_mode))
            continue;
        gmtime_r(&st.st_mtime, &tm);
        strftime(when, sizeof when, "%Y-%m-%dT%H:%M:%SZ", &tm);
        app_buf item = { 0 };
        candidate_meta(&item, full);
        if (item.failed) {
            app_buf_free(&item);
            b.failed = 1;
            break;
        }
        app_buf_puts(&b, first ? "{" : ",{");
        first = 0;
        char *p1 = strchr(item.p, '\x01'), *p2 = strchr(item.p, '\x02');
        app_buf_put(&b, item.p, (size_t)(p1 - item.p));
        app_buf_puts(&b, "\"modified\":");
        app_buf_jstr(&b, when, strlen(when));
        app_buf_puts(&b, ",\"name\":");
        app_buf_jstr(&b, names[i], strlen(names[i]));
        app_buf_puts(&b, ",");
        app_buf_put(&b, p1 + 1, (size_t)(p2 - p1 - 1));
        app_buf_printf(&b, ",\"size\":%lld", (long long)st.st_size);
        app_buf_puts(&b, p2 + 1);
        app_buf_puts(&b, "}");
        app_buf_free(&item);
    }
    app_buf_puts(&b, "]}");
    for (size_t i = 0; i < n; i++) free(names[i]);
    free(names);
    return reply_buf(res, 200, &b);
}

/* ---- bin ------------------------------------------------------------------------------------- */

/* admin.go's bin handlers: 405 with Allow. */
static int method_not_allowed(ok_response *res, const char *allow)
{
    return app_error(res, 405, "method_not_allowed", "method_not_allowed") || ok_res_header(res, "Allow", allow) ? -1 : 0;
}

static int bin_list(app *a, const ok_request *req, ok_response *res)
{
    app_cli_res r;
    if (strcmp(ok_req_method(req), "GET") != 0) return method_not_allowed(res, "GET");
    if (cli_sync(a, "trash-list", NULL, 0, &r) != 0) {
        int rc = app_cli_http_error(res, &r);
        app_cli_free(&r);
        return rc;
    }
    const app_jv *items = app_json_get(r.doc, "items");
    if (!items || items->type != 'a') {
        app_cli_free(&r);
        return app_error(res, 500, "cli_bad_output", "core trash-list did not return items");
    }
#ifdef NATIVE_HAVE_POOL
    /* Go binRows: member items as items of their pool, one row per operation / deleted pool */
    if (pools_on(a)) {
        char *rows = pool_bin_rows(r.obj, r.obj_len);
        app_cli_free(&r);
        if (!rows) return app_error(res, 500, "internal_error", "cannot group the bin rows");
        int rc = app_json(res, 200, rows);
        free(rows);
        return rc;
    }
#endif
    /* No pool registry here: plain items as they are; items of member directories (reserved
     * names) are flagged like Go does when no shared directory is registered. */
    app_buf b = { 0 };
    int first = 1;
    app_buf_puts(&b, "{\"items\":[");
    for (const app_jv *it = items->child; it; it = it->next) {
        if (it->type != 'o') continue;
        const app_jv *dn = app_json_get(it, "dir_name");
        app_buf_puts(&b, first ? "" : ",");
        first = 0;
        if (dn && dn->type == 's' && prefix(dn->str, RESERVED_PREFIX) && !app_json_get(it, "pool_member_unregistered")) {
            app_buf_put(&b, it->raw, it->raw_len - 1);
            app_buf_puts(&b, it->count ? ",\"pool_member_unregistered\":true}" : "\"pool_member_unregistered\":true}");
        } else {
            app_buf_put(&b, it->raw, it->raw_len);
        }
    }
    app_buf_puts(&b, "]}");
    app_cli_free(&r);
    return reply_buf(res, 200, &b);
}

static int hexval(char c)
{
    return c >= '0' && c <= '9' ? c - '0' : c >= 'a' && c <= 'f' ? c - 'a' + 10 : c >= 'A' && c <= 'F' ? c - 'A' + 10 : -1;
}

/* Go strictQueryUnescape: '+' is a space, every '%' starts two hex digits, the result is valid
 * UTF-8. NULL if malformed. */
static char *query_unescape(const char *s, size_t n, size_t *out_len)
{
    char *d = malloc(n + 1);
    size_t o = 0;
    if (!d) return NULL;
    for (size_t i = 0; i < n; i++) {
        if (s[i] != '%') {
            d[o++] = s[i] == '+' ? ' ' : s[i];
            continue;
        }
        int hi = i + 2 < n ? hexval(s[i + 1]) : -1, lo = i + 2 < n ? hexval(s[i + 2]) : -1;
        if (hi < 0 || lo < 0) {
            free(d);
            return NULL;
        }
        d[o++] = (char)(hi << 4 | lo);
        i += 2;
    }
    d[o] = '\0';
    if (!app_utf8_valid(d, o)) {
        free(d);
        return NULL;
    }
    *out_len = o;
    return d;
}

static int str_cmp(const void *x, const void *y)
{
    return strcmp(*(char *const *)x, *(char *const *)y);
}

/* Go parseBrowseQuery(raw, itemRelative=true): 0 with *path (malloc'd, "" for none), else 1 with
 * the reply set. */
static int browse_query(const char *q, ok_response *res, char **path, size_t *path_len)
{
    char *unknown[8];
    size_t nunk = 0, npairs = 1;
    int rc = 1;
    *path = NULL;
    *path_len = 0;
    if (!q[0]) return (*path = strdup("")) ? 0 : -1;
    for (const char *c = q; *c; c++) npairs += *c == '&';
    if (npairs > 8) return bad_arg(res, "malformed query string") ? -1 : 1;
    int npath = 0;
    const char *s = q;
    for (;;) {
        const char *amp = strchr(s, '&'), *end = amp ? amp : s + strlen(s), *eq = memchr(s, '=', (size_t)(end - s));
        size_t kl, vl;
        char *k, *v;
        if (end == s || !eq) {
            bad_arg(res, "malformed query string");
            goto out;
        }
        k = query_unescape(s, (size_t)(eq - s), &kl);
        v = query_unescape(eq + 1, (size_t)(end - eq - 1), &vl);
        if (!k || !v) {
            free(k);
            free(v);
            bad_arg(res, "malformed query string");
            goto out;
        }
        if (kl != 4 || strcmp(k, "path") != 0) {
            int dup = 0;
            for (size_t i = 0; i < nunk; i++) dup |= !strcmp(unknown[i], k) && strlen(unknown[i]) == kl;
            if (dup) free(k);
            else unknown[nunk++] = k;
            free(v);
        } else {
            free(k);
            if (npath++) free(v);
            else {
                *path = v;
                *path_len = vl;
            }
        }
        if (!amp) break;
        s = amp + 1;
    }
    if (nunk) {
        app_buf m = { 0 };
        qsort(unknown, nunk, sizeof *unknown, str_cmp);
        app_buf_puts(&m, "unknown query parameters: [");
        for (size_t i = 0; i < nunk; i++) {
            app_buf_puts(&m, i ? " " : "");
            app_buf_puts(&m, unknown[i]);
        }
        app_buf_puts(&m, "]");
        rc = m.failed ? -1 : (bad_arg(res, m.p) ? -1 : 1);
        app_buf_free(&m);
        goto out;
    }
    if (npath > 1) {
        bad_arg(res, "path given more than once");
        goto out;
    }
    if (!*path && !(*path = strdup(""))) {
        rc = -1;
        goto out;
    }
    rc = 0;
out:
    for (size_t i = 0; i < nunk; i++) free(unknown[i]);
    if (rc != 0) {
        free(*path);
        *path = NULL;
    }
    return rc;
}

static int bin_browse(app *a, const ok_request *req, ok_response *res, const char *id, size_t id_len)
{
    char *path;
    size_t plen;
    char idbuf[33];
    if (strcmp(ok_req_method(req), "GET") != 0) return method_not_allowed(res, "GET");
    if (id_len != 32 || !is_hex_lower(id, 32)) return bad_arg(res, "invalid bin item id");
    memcpy(idbuf, id, 32);
    idbuf[32] = '\0';
    int q = browse_query(ok_req_query(req), res, &path, &plen);
    if (q != 0) return q < 0 ? -1 : 0;
    if (memchr(path, 0, plen)) {
        free(path);
        return bad_arg(res, "bad argument");
    }
    const char *args[] = { idbuf, path };
    app_cli_res r;
    int rc;
#ifdef NATIVE_HAVE_POOL
    /* a row of a shared directory: the merged listing of its members (Go Pools.binBrowse) */
    if (pools_on(a) && (rc = pool_bin_browse(a, idbuf, path, res)) != 1) {
        free(path);
        return rc < 0 ? -1 : 0;
    }
#endif
    if (cli_sync(a, "trash-browse", args, plen ? 2 : 1, &r) != 0) {
        rc = app_cli_http_error(res, &r);
    } else {
        const app_jv *entries = app_json_get(r.doc, "entries");
        rc = entries && entries->type == 'a'
                 ? app_json_n(res, 200, r.obj, r.obj_len)
                 : app_error(res, 500, "cli_bad_output", "core trash-browse did not return entries");
    }
    app_cli_free(&r);
    free(path);
    return rc;
}

/* ^[A-Za-z0-9][A-Za-z0-9._:\-]{0,127}$ */
static int bin_id_ok(const app_jv *v)
{
    if (v->len < 1 || v->len > 128 || v->len != strlen(v->str)) return 0;
    for (size_t i = 0; i < v->len; i++) {
        char c = v->str[i];
        int alnum = (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9');
        if (!alnum && (i == 0 || (c != '.' && c != '_' && c != ':' && c != '-'))) return 0;
    }
    return 1;
}

/* Shared directories in the bin (Go: pool_bin.go). This daemon has no bin routes of its own for
 * them, so a restore or purge of a row of a member directory (its name is reserved, or the
 * registry lists it), and an empty while the bin holds any such row, are refused (409): the core
 * would bypass the registry, the journal and the placement rules. While the registry or journal
 * cannot be used, nothing can be told apart and every mutation is refused (500). The caller holds
 * a->data_mu (pool changes hold it too). id NULL: empty. Returns 1 when the reply is set. */
static int bin_pool_guard(app *a, ok_response *res, const char *id)
{
    app_cli_res r;
    if (cli_sync(a, "trash-list", NULL, 0, &r) != 0) {
        app_cli_http_error(res, &r);
        app_cli_free(&r);
        return 1;
    }
    const app_jv *items = app_json_get(r.doc, "items");
    if (!items || items->type != 'a') {
        app_cli_free(&r);
        app_error(res, 500, "cli_bad_output", "core trash-list did not return items");
        return 1;
    }
    int refused = 0, unknown = 0;
    for (const app_jv *it = items->child; it && !refused && !unknown; it = it->next) {
        if (it->type != 'o') continue;
        const app_jv *iid = app_json_get(it, "id"), *dir = app_json_get(it, "dir"), *dn = app_json_get(it, "dir_name");
        if (id && !(iid && iid->type == 's' && !strcmp(iid->str, id))) continue;
        if (dn && dn->type == 's' && prefix(dn->str, RESERVED_PREFIX)) refused = 1;
#ifdef NATIVE_HAVE_POOL
        int m = pool_registered_member(dir && dir->type == 's' ? dir->str : NULL);
        if (m > 0) refused = 1;
        else if (m < 0) unknown = 1;
#else
        (void)dir;
#endif
    }
#ifdef NATIVE_HAVE_POOL
    if (!refused && !unknown && pool_registered_member(NULL) < 0) unknown = 1;
#endif
    app_cli_free(&r);
    if (unknown && !refused) {
        app_error(res, 500, "pool_registry_unavailable",
                  "the registry of shared directories cannot be used, so bin items of shared directories cannot be told apart; the bin is not changed");
        return 1;
    }
    if (refused) {
        app_error(res, 409, "conflict",
                  id ? "the item belongs to a shared directory; restore or delete the shared directory itself (/api/pools)"
                     : "the bin holds items of shared directories; empty is refused (purge plain items one by one, or delete the shared directories through /api/pools)");
        return 1;
    }
    return 0;
}

static int bin_mutation(app *a, const ok_request *req, ok_response *res, const char *op)
{
    app_jv *body;
    int rc;
    if (strcmp(ok_req_method(req), "POST") != 0) return method_not_allowed(res, "POST");
    if ((rc = read_body(req, res, 0, &body)) != 0) return rc < 0 ? -1 : 0;
    const app_jv *id = NULL;
    char cmd[32];
    snprintf(cmd, sizeof cmd, "trash-%s", op);
    if (strcmp(op, "restore") != 0 && !confirmed(body)) {
        rc = app_error(res, 400, "confirmation_required", "set confirm: true to permanently delete bin items");
        goto out;
    }
    if (!strcmp(op, "empty") && app_json_get(body, "id")) {
        rc = bad_arg(res, "use /admin/bin/purge to permanently delete a single item");
        goto out;
    }
    if (strcmp(op, "empty") != 0) {
        if (!(id = req_string(body, "id", res))) {
            rc = 0;
            goto out;
        }
        if (!bin_id_ok(id)) {
            rc = bad_arg(res, "invalid bin item id");
            goto out;
        }
        const app_jv *name = app_json_get(body, "name");
        if (!strcmp(op, "restore") && name && name->type != 'n' && (name->type != 's' || !name->len)) {
            rc = bad_arg(res, "name must be a non-empty string");
            goto out;
        }
    }
    if (guard(a, res, app_cli_http_error)) {
        rc = 0;
        goto out;
    }
    const char *args[] = { id ? id->str : NULL };
    app_cli_res r;
#ifdef NATIVE_HAVE_POOL
    if (pools_on(a)) {
        /* Go handleBinMutation + pool_bin.go: a pool row is restored / purged by the pool layer,
         * deleted shared directories are purged through it before an empty; the decision and the
         * core command are one step under data_mu (pool_api.h). */
        const app_jv *nm = app_json_get(body, "name");
        const char *name = nm && nm->type == 's' ? nm->str : NULL;
        int purged = 0, pr;
        pthread_mutex_lock(&a->data_mu);
        if (!strcmp(op, "empty")) pr = pool_bin_empty_prepare(a, res, &purged);
        else if (!strcmp(op, "restore")) pr = pool_bin_restore(a, id->str, name, res);
        else pr = pool_bin_purge(a, id->str, res);
        if (!strcmp(op, "empty") ? pr != 0 : pr != 1) {
            pthread_mutex_unlock(&a->data_mu);
            rc = pr < 0 ? -1 : 0;
            goto out;
        }
        int cr = cli_sync(a, cmd, args, id ? 1 : 0, &r);
        if (cr == 0 && !strcmp(op, "empty")) pool_bin_empty_done();
        pthread_mutex_unlock(&a->data_mu);
        if (cr != 0) {
            rc = app_cli_http_error(res, &r);
        } else if (purged > 0 && r.doc && r.doc->type == 'o') {
            app_buf b = { 0 };
            app_buf_put(&b, r.obj, r.obj_len - 1);
            app_buf_printf(&b, "%s\"shared_directories_purged\":%d}", r.doc->count ? "," : "", purged);
            rc = reply_buf(res, 200, &b);
        } else {
            rc = app_json_n(res, 200, r.obj, r.obj_len);
        }
        app_cli_free(&r);
        goto out;
    }
#endif
    /* a restore writes into live directories: not in the middle of a files/DAV sequence, and
     * the shared-directory check below sees the bin as the mutation will */
    pthread_mutex_lock(&a->data_mu);
    if (bin_pool_guard(a, res, id ? id->str : NULL)) {
        pthread_mutex_unlock(&a->data_mu);
        rc = 0;
        goto out;
    }
    int cr = cli_sync(a, cmd, args, id ? 1 : 0, &r);
    pthread_mutex_unlock(&a->data_mu);
    rc = cr == 0 ? app_json_n(res, 200, r.obj, r.obj_len) : app_cli_http_error(res, &r);
    app_cli_free(&r);
out:
    app_json_free(body);
    return rc;
}

/* ---- dispatch -------------------------------------------------------------------------------- */

static int not_implemented(ok_response *res, const char *what)
{
    char m[256];
    snprintf(m, sizeof m, "not available in the native daemon: %s", what);
    return app_error(res, 501, "not_implemented", m);
}

int admin_handle(app *a, const ok_request *req, ok_response *res)
{
    const char *m = ok_req_method(req), *p = ok_req_path(req);
    int get = !strcmp(m, "GET"), post = !strcmp(m, "POST"), put = !strcmp(m, "PUT");
    app_jv *body = NULL;
    int rc;

    if (!strcmp(p, "/admin/bin") || !strcmp(p, "/admin/bin/") || prefix(p, "/admin/bin/")) {
        if (app_require_admin(req, res)) return 0;
        if (!strcmp(p, "/admin/bin") || !strcmp(p, "/admin/bin/")) return bin_list(a, req, res);
        const char *op = p + strlen("/admin/bin/");
        if (!strcmp(op, "restore") || !strcmp(op, "purge") || !strcmp(op, "empty")) return bin_mutation(a, req, res, op);
        size_t n = strlen(op);
        if (n >= 7 && !strcmp(op + n - 7, "/browse") && !memchr(op, '/', n - 7)) return bin_browse(a, req, res, op, n - 7);
        return app_error(res, 404, "not_found", "not_found");
    }
    if (!prefix(p, "/api/")) return 1;
    if (app_require_admin(req, res)) return 0;
    if (post || put) {
        if ((rc = read_body(req, res, 1, &body)) != 0) return rc < 0 ? -1 : 0;
    }

    if (get && !strcmp(p, "/api/status")) rc = api_status(a, res);
    else if (get && !strcmp(p, "/api/insights")) rc = api_insights(a, res);
    else if (post && !strcmp(p, "/api/stores")) rc = api_register(a, res, body);
    else if (post && !strcmp(p, "/api/stores/remove")) rc = api_remove_store(a, res, body);
    else if (post && !strcmp(p, "/api/dirs")) rc = api_mkdir(a, res, body);
    else if (post && !strcmp(p, "/api/check")) rc = submit(a, res, "check", "{}", "check", NULL, 0);
    else if (post && !strcmp(p, "/api/repair")) rc = api_repair(a, res, body);
    else if (post && !strcmp(p, "/api/rebalance")) rc = api_rebalance(a, res, body);
    else if (post && !strcmp(p, "/api/cleanup/plan")) rc = submit(a, res, "cleanup-plan", "{}", "cleanup-plan", NULL, 0);
    else if (post && !strcmp(p, "/api/cleanup/apply")) rc = api_cleanup_apply(a, res, body);
    else if (post && !strcmp(p, "/api/recovery/rebuild")) rc = api_rebuild(a, res, body);
    else if (get && !strcmp(p, "/api/recovery/candidates")) rc = api_candidates(a, res);
    else if (post && !strcmp(p, "/api/recovery/promote")) rc = api_promote(a, res, body);
    else if (post && !strcmp(p, "/api/recovery/discard")) rc = api_discard(a, res, body);
    else if (!strcmp(p, "/api/pools") || prefix(p, "/api/pools/")) rc = not_implemented(res, "shared directories (no pool module)");
    else if (get && !strcmp(p, "/api/jobs")) rc = api_jobs(a, res);
    else if (get && !strcmp(p, "/api/events")) rc = api_events(a, res);
    else if (post && prefix(p, "/api/jobs/") && strlen(p) >= 17 && !strcmp(p + strlen(p) - 7, "/cancel")) {
        size_t n = strlen(p) - 10 - 7;
        char id[64];
        if (n == 0 || n >= sizeof id || memchr(p + 10, '/', n)) {
            rc = app_error(res, 404, "not_found", "not_found");
        } else {
            memcpy(id, p + 10, n);
            id[n] = '\0';
            rc = api_cancel(a, res, id);
        }
    } else if (get && prefix(p, "/api/jobs/") && strlen(p) > 10) {
        rc = strchr(p + 10, '/') ? app_error(res, 404, "not_found", "not_found") : api_job(a, res, p + 10);
    } else if ((get || put) && (!strcmp(p, "/api/listener") || !strcmp(p, "/api/share"))) {
        rc = not_implemented(res, "LAN listener and network share (loopback only)");
    } else {
        rc = app_error(res, 404, "not_found", "not_found");
    }
    app_json_free(body);
    return rc;
}
