/* net_service.c - user API listener and WebDAV share lifecycle, admin routes and per-request policy
 * (linux/server/listener.go, share.go, userapi.go, admin.go; linux/dav dav.go authorizeRequest).
 * See net_service.h and native/LISTENERS.md. */
#include "net_service.h"

#include "app.h"
#include "net_json.h"
#include "net_okcore.h"

#include <errno.h>
#include <limits.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <unistd.h>

#define NET_JSON_BODY_MAX (64 * 1024) /* Go MaxJSONBody */
#define NET_USER_SPOOL_FLOOR (1024ULL * 1024ULL) /* allows 1 MiB /v1/batch even with tiny max_upload_bytes */
#define NET_DEFAULT_SPOOL_CAP (8ULL << 30) /* Go okdiskd default --max-temp-bytes (clamped to OK_MAX_UPLOAD) */
#define HDR 512

struct net_policy {
    int refs; /* __atomic */
    unsigned long long gen;
    net_kind kind;
    net_listener_cfg ucfg; /* user: validated config (allowed_hosts, max_upload_bytes, host) */
    int host_loopback;     /* the bound address is loopback */
    int writable;          /* share */
    net_acl *acl;          /* share: NULL = no ACL */
};

struct net_inst {
    net_service *svc;
    net_kind kind;
    ok_app *app;
    pthread_t thr;
    char host[NET_IP_TEXT];
    unsigned port;
    size_t max_upload; /* OkCore pre-spool ceiling for this bound listener */
    int loopback;
    net_policy *pol; /* current (svc->mu) */
    int retired;     /* svc->mu: replaced or disabled, stopping */
};

typedef struct slot {
    net_inst *active;
    char last_error[1024];
} slot;

struct net_service {
    pthread_mutex_t mu;       /* slots, policies, flags, notice copy */
    pthread_mutex_t apply_mu; /* admin changes, start, close; the config file; held across bind/stop */
    net_hooks h;
    net_options o;
    net_config_file cfg; /* apply_mu */
    unsigned admin_port;
    int started, closing;
    slot user, share;
    char *notice;          /* mu: copy of cfg.data.notice for status */
    long long user_max_upload; /* mu: live cfg.data.user.max_upload_bytes */
    int has_user_config;       /* mu: service.json existed or PUT /api/listener saved */
    unsigned long long gen; /* mu */
};

/* ---- policies ---------------------------------------------------------------------------------- */

static void pol_unref(net_policy *p)
{
    if (!p || __atomic_sub_fetch(&p->refs, 1, __ATOMIC_ACQ_REL) != 0) return;
    net_listener_cfg_free(&p->ucfg);
    net_acl_free(p->acl);
    free(p);
}

static net_policy *pol_ref(net_policy *p)
{
    __atomic_add_fetch(&p->refs, 1, __ATOMIC_ACQ_REL);
    return p;
}

static net_policy *pol_new(net_service *s, net_kind k)
{
    net_policy *p = calloc(1, sizeof *p);
    if (!p) return NULL;
    p->refs = 1;
    p->kind = k;
    pthread_mutex_lock(&s->mu);
    p->gen = ++s->gen;
    pthread_mutex_unlock(&s->mu);
    return p;
}

/* ---- small helpers ----------------------------------------------------------------------------- */

static int is_closing(net_service *s)
{
    pthread_mutex_lock(&s->mu);
    int c = s->closing;
    pthread_mutex_unlock(&s->mu);
    return c;
}

static int err_reply(ok_response *res, int status, const char *code, const char *msg, int retry)
{
    if (app_error(res, status, code, msg) != 0) return -1;
    if (retry) ok_res_header(res, "Retry-After", "5");
    return 0;
}

static void slot_error(net_service *s, slot *sl, const char *msg)
{
    pthread_mutex_lock(&s->mu);
    snprintf(sl->last_error, sizeof sl->last_error, "%s", msg ? msg : "");
    pthread_mutex_unlock(&s->mu);
}

static void refresh_notice(net_service *s) /* apply_mu held */
{
    char *n = s->cfg.data.notice && s->cfg.data.notice[0] ? strdup(s->cfg.data.notice) : NULL;
    pthread_mutex_lock(&s->mu);
    free(s->notice);
    s->notice = n;
    pthread_mutex_unlock(&s->mu);
}

static void refresh_user_config(net_service *s) /* apply_mu held */
{
    long long lim = s->cfg.data.user.max_upload_bytes;
    pthread_mutex_lock(&s->mu);
    s->user_max_upload = lim > 0 ? lim : NET_DEFAULT_MAX_UPLOAD;
    s->has_user_config = 1;
    pthread_mutex_unlock(&s->mu);
}

static size_t spool_cap_for(const net_service *s, net_kind k, const net_policy *pol)
{
    unsigned long long host_cap = (unsigned long long)OK_MAX_UPLOAD;
    unsigned long long want;
    if (k == NET_SHARE) {
        want = s->o.share_max_upload ? (unsigned long long)s->o.share_max_upload : NET_DEFAULT_SPOOL_CAP;
        if (want < NET_JSON_BODY_MAX) want = NET_JSON_BODY_MAX;
    } else {
        unsigned long long cap = s->o.user_max_upload ? (unsigned long long)s->o.user_max_upload : NET_DEFAULT_SPOOL_CAP;
        unsigned long long lim =
            pol && pol->ucfg.max_upload_bytes > 0 ? (unsigned long long)pol->ucfg.max_upload_bytes
                                                  : (unsigned long long)NET_DEFAULT_MAX_UPLOAD;
        unsigned long long floor = cap < NET_USER_SPOOL_FLOOR ? cap : NET_USER_SPOOL_FLOOR;
        if (floor < NET_JSON_BODY_MAX) floor = NET_JSON_BODY_MAX;
        want = lim < cap ? lim : cap;
        if (want < floor) want = floor;
    }
    if (want > host_cap) want = host_cap;
    return (size_t)want;
}

static int lower_eq(const char *a, const char *b)
{
    return strcasecmp(a, b) == 0;
}

/* Go userapi.go parseHostHeader name part (lower-cased) into out. */
static void host_name(const char *h, char *out, size_t cap)
{
    size_t n = strlen(h), end = n;
    if (h[0] == '[') {
        const char *rb = strchr(h, ']');
        if (rb) end = (size_t)(rb - h) + 1;
    } else {
        const char *c = strrchr(h, ':');
        if (c) end = (size_t)(c - h);
    }
    if (end >= cap) end = cap - 1;
    for (size_t i = 0; i < end; i++) out[i] = (char)(h[i] >= 'A' && h[i] <= 'Z' ? h[i] + 32 : h[i]);
    out[end] = 0;
}

/* Go userapi.go isLoopbackHost. */
static int loopback_name(const char *name)
{
    size_t n = strlen(name), a = 0;
    const char *t = net_trim_space(name, n, &n);
    while (n && (t[a] == '[' || t[a] == ']')) a++, n--;
    while (n && (t[a + n - 1] == '[' || t[a + n - 1] == ']')) n--;
    if (n == 9 && !strncasecmp(t + a, "localhost", 9)) return 1;
    char low[NET_IP_TEXT];
    if (n >= sizeof low) return 0;
    for (size_t i = 0; i < n; i++) low[i] = (char)(t[a + i] >= 'A' && t[a + i] <= 'Z' ? t[a + i] + 32 : t[a + i]);
    net_ip ip;
    if (net_ip_parse(low, n, &ip) != 0) return 0;
    ip = net_ip_unmap(ip);
    return net_ip_is_loopback(&ip);
}

/* Go dav/path.go isLoopbackHostHeader (parseAuthority with default port 80). */
static int loopback_authority(const char *raw)
{
    size_t n = strlen(raw);
    while (n && (raw[n - 1] == ' ' || raw[n - 1] == '\t')) n--;
    while (n && (*raw == ' ' || *raw == '\t')) raw++, n--;
    if (!n) return 0;
    const char *rest;
    size_t rl;
    int v6 = 0, lo = 0;
    if (raw[0] == '[') {
        const char *e = memchr(raw, ']', n);
        if (!e) return 0;
        net_ip ip;
        if (net_ip_parse(raw + 1, (size_t)(e - raw - 1), &ip) != 0 || ip.is4 || net_ip_is_4in6(&ip)) return 0;
        v6 = 1;
        lo = net_ip_is_loopback(&ip);
        rest = e + 1;
        rl = n - (size_t)(rest - raw);
    } else {
        const char *c = memchr(raw, ':', n);
        size_t hl = c ? (size_t)(c - raw) : n;
        if (!hl) return 0;
        for (size_t i = 0; i < hl; i++) {
            char ch = raw[i];
            if (!((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '.' ||
                  ch == '_'))
                return 0;
        }
        if (hl == 9 && !strncasecmp(raw, "localhost", 9)) lo = 1;
        else {
            net_ip ip;
            lo = net_ip_parse(raw, hl, &ip) == 0 && ip.is4 && net_ip_is_loopback(&ip);
        }
        rest = raw + hl;
        rl = n - hl;
    }
    (void)v6;
    if (rl) {
        if (rest[0] != ':' || rl == 1 || rl > 6) return 0;
        unsigned long port = 0;
        for (size_t i = 1; i < rl; i++) {
            if (rest[i] < '0' || rest[i] > '9') return 0;
            port = port * 10 + (unsigned long)(rest[i] - '0');
        }
        if (port == 0 || port > 65535) return 0;
    }
    return lo;
}

static int has_header(const ok_request *req, const char *name)
{
    char v[8];
    return ok_req_header(req, name, v, sizeof v) != OK_PARAM_MISSING;
}

/* ---- listener instances ------------------------------------------------------------------------- */

static int inst_dispatch(const ok_request *req, ok_response *res, void *user);

static void *inst_thread(void *arg)
{
    net_inst *i = arg;
    if (ok_app_run(i->app) != 0)
        fprintf(stderr, "okdisk-native: ERROR %s: listener on %s:%u stopped: %s\n", i->kind == NET_USER ? "listener" : "share",
                i->host, i->port, strerror(errno));
    return NULL;
}

/* Bind and start serving. pol is adopted (also on failure). NULL + err (bind_failed/start_failed). */
static net_inst *inst_open(net_service *s, net_kind k, const char *host, long long port, net_policy *pol, net_err *err)
{
    net_inst *i = calloc(1, sizeof *i);
    net_ip ip;
    const char *why = NULL;
    snprintf(err->code, sizeof err->code, "bind_failed");
    if (!i) {
        snprintf(err->msg, sizeof err->msg, "cannot bind %s:%lld: out of memory", host, port);
        pol_unref(pol);
        return NULL;
    }
    i->svc = s;
    i->kind = k;
    i->pol = pol;
    snprintf(i->host, sizeof i->host, "%s", host);
    i->port = (unsigned)port;
    if (net_ip_parse(host, strlen(host), &ip) == 0) ip = net_ip_unmap(ip);
    i->loopback = net_ip_is_loopback(&ip);
    pol->host_loopback = i->loopback;
    ok_config cfg;
    memset(&cfg, 0, sizeof cfg);
    if (net_ok_bind(&cfg, i->host, &ip, &why) != 0) {
        snprintf(err->msg, sizeof err->msg, "cannot bind %s:%lld: %s", host, port, why);
        goto fail;
    }
    cfg.port = (unsigned)port;
    /* A service listener (net_okcore.h): every method reaches write_handler only; no routes,
     * assets or fallback, so nothing of the admin site can ever be served here. */
    cfg.write_handler = inst_dispatch;
    cfg.user = i;
    cfg.workers = s->o.workers ? s->o.workers : 4;
    cfg.timeout_ms = s->o.timeout_ms ? s->o.timeout_ms : 60000;
    cfg.max_clients = s->o.max_clients ? s->o.max_clients : 64;
    /* Finite pre-spool ceiling: bounded by live max_upload_bytes and the daemon's temp budget
     * (never blindly 1 TiB), so an oversized request cannot exhaust scratch space before handlers. */
    cfg.max_upload = spool_cap_for(s, k, pol);
    i->max_upload = cfg.max_upload;
    if (!(i->app = ok_app_open(&cfg))) {
        snprintf(err->msg, sizeof err->msg, "cannot bind %s:%lld: %s", host, port, strerror(errno));
        goto fail;
    }
    if (ok_app_port(i->app) != (unsigned)port) {
        snprintf(err->msg, sizeof err->msg, "cannot bind %s:%lld: bound port %u instead", host, port, ok_app_port(i->app));
        ok_app_free(i->app);
        goto fail;
    }
    int rc = pthread_create(&i->thr, NULL, inst_thread, i);
    if (rc != 0) {
        snprintf(err->code, sizeof err->code, "start_failed");
        snprintf(err->msg, sizeof err->msg, "cannot start the listener thread: %s", strerror(rc));
        ok_app_free(i->app);
        goto fail;
    }
    return i;
fail:
    pol_unref(pol);
    free(i);
    return NULL;
}

/* Stop (running handlers finish first), join, free. The caller has already detached it from its
 * slot and marked it retired under s->mu. */
static void inst_close(net_inst *i)
{
    if (!i) return;
    ok_app_stop(i->app);
    pthread_join(i->thr, NULL);
    ok_app_free(i->app);
    pol_unref(i->pol);
    free(i);
}

static net_inst *slot_detach(net_service *s, slot *sl)
{
    pthread_mutex_lock(&s->mu);
    net_inst *old = sl->active;
    sl->active = NULL;
    if (old) old->retired = 1;
    pthread_mutex_unlock(&s->mu);
    return old;
}

/* ---- request entry (user and share ports) ------------------------------------------------------- */

static int user_gate(const net_req *nr, const ok_request *req, ok_response *res)
{
    char h[HDR], name[HDR], v[HDR];
    const net_policy *p = nr->pol_;
    int r = ok_req_header(req, "Host", h, sizeof h);
    if (r != OK_PARAM_OK) return err_reply(res, r == OK_PARAM_MISSING || !h[0] ? 400 : 421, "bad_host",
                                           r == OK_PARAM_MISSING ? "Host header required" : "Host not allowed", 0) ? -1 : 1;
    host_name(h, name, sizeof name);
    if (!name[0]) return err_reply(res, 400, "bad_host", "Host header required", 0) ? -1 : 1;
    if (loopback_name(p->ucfg.host) && !loopback_name(name))
        return err_reply(res, 421, "bad_host", "Host not allowed", 0) ? -1 : 1;
    if (p->ucfg.n_allowed) {
        size_t k = 0;
        while (k < p->ucfg.n_allowed && !lower_eq(p->ucfg.allowed_hosts[k], name)) k++;
        if (k == p->ucfg.n_allowed) return err_reply(res, 421, "bad_host", "Host not allowed", 0) ? -1 : 1;
    }
    if (has_header(req, "Origin"))
        return err_reply(res, 403, "origin_not_allowed", "browser origins are not accepted", 0) ? -1 : 1;
    r = ok_req_header(req, "Sec-Fetch-Site", v, sizeof v);
    if (r != OK_PARAM_MISSING && !(r == OK_PARAM_OK && (!v[0] || !strcmp(v, "none") || !strcmp(v, "same-origin"))))
        return err_reply(res, 403, "cross_site_request", "cross-site browser requests are not accepted", 0) ? -1 : 1;
    return 0;
}

static int inst_dispatch(const ok_request *req, ok_response *res, void *user)
{
    net_inst *i = user;
    net_service *s = i->svc;
    net_req nr;
    memset(&nr, 0, sizeof nr);
    pthread_mutex_lock(&s->mu);
    int closing = s->closing, retired = i->retired;
    net_policy *pol = pol_ref(i->pol);
    pthread_mutex_unlock(&s->mu);
    nr.kind = i->kind;
    nr.pol_ = pol;
    nr.inst_ = i;
    nr.port = i->port;
    nr.loopback_only = i->loopback;
    nr.has_peer = net_ok_peer(req, &nr.peer);
    nr.writes_ok = s->h.writes_possible ? s->h.writes_possible(s->h.ctx) == 1 : 1;
    nr.max_upload_bytes = pol->ucfg.max_upload_bytes;
    int rc;
    if (i->kind == NET_SHARE) {
        /* Draining and retirement are the first checks of net_share_guard (Go requestGuard), so
         * the hook answers them in the DAV or direct-API style. */
        rc = s->h.share_handle ? s->h.share_handle(s->h.ctx, &nr, req, res) : 1;
        if (rc == 1) rc = ok_res_empty(res, 404) ? -1 : 0;
        pol_unref(pol);
        return rc;
    }
    const char *m = ok_req_method(req), *p = ok_req_path(req);
    if (closing) rc = err_reply(res, 503, "shutting_down", "the service is shutting down; retry shortly", 1);
    else if (retired) rc = err_reply(res, 503, "listener_reconfigured", "listener settings changed; reconnect", 1);
    else if (!strcmp(m, "OPTIONS")) rc = err_reply(res, 405, "method_not_allowed", "OPTIONS is not allowed", 0);
    else if (has_header(req, "Transfer-Encoding"))
        rc = err_reply(res, 411, "length_required", "Transfer-Encoding is not accepted; send Content-Length", 0);
    else if ((rc = user_gate(&nr, req, res)) != 0) rc = rc < 0 ? -1 : 0;
    else if (strncmp(p, "/v1/", 4) != 0) rc = err_reply(res, 404, "not_found", "not_found", 0);
    else {
        rc = s->h.user_handle ? s->h.user_handle(s->h.ctx, &nr, req, res) : 1;
        if (rc == 1) rc = err_reply(res, 404, "not_found", "not_found", 0);
    }
    pol_unref(pol);
    return rc;
}

/* ---- per-request policy ------------------------------------------------------------------------- */

static net_access clamp(const net_req *nr, net_access l)
{
    return !nr->writes_ok && l == NET_RW ? NET_RO : l;
}

net_access net_dir_access(const net_req *nr, const char *id)
{
    const net_policy *p = nr->pol_;
    if (nr->kind == NET_USER) return clamp(nr, NET_RW);
    if (!p->acl) return clamp(nr, p->writable ? NET_RW : NET_RO);
    if (!nr->has_peer || !id || !id[0]) return NET_NONE;
    return clamp(nr, net_acl_eval(p->acl, &nr->peer, id));
}

int net_root_child_visible(const net_req *nr, const char *id)
{
    if (!nr->pol_->acl) return 1;
    return nr->has_peer && id && net_acl_eval(nr->pol_->acl, &nr->peer, id) >= NET_RO;
}

int net_share_writable(const net_req *nr)
{
    net_service *s = nr->inst_->svc;
    pthread_mutex_lock(&s->mu);
    const net_policy *p = nr->inst_->pol;
    int w = p->acl ? net_acl_has_any_write(p->acl) : p->writable;
    pthread_mutex_unlock(&s->mu);
    return w && nr->writes_ok;
}

size_t net_req_acl_rules(const net_req *nr)
{
    return net_acl_len(nr->pol_->acl);
}

int net_req_recheck(const net_req *nr)
{
    net_service *s = nr->inst_->svc;
    pthread_mutex_lock(&s->mu);
    int st = 0;
    if (s->closing || nr->inst_->retired) st = 503;
    else if (nr->kind == NET_SHARE && nr->inst_->pol->gen != nr->pol_->gen) st = nr->inst_->pol->acl ? 403 : 405;
    pthread_mutex_unlock(&s->mu);
    return st;
}

int net_share_guard(const net_req *nr, const ok_request *req)
{
    char v[HDR], h[HDR];
    net_service *s = nr->inst_->svc;
    pthread_mutex_lock(&s->mu);
    int draining = s->closing || nr->inst_->retired;
    pthread_mutex_unlock(&s->mu);
    if (draining) return 503;
    int r = ok_req_header(req, "Host", h, sizeof h);
    if (r == OK_PARAM_MISSING || (r == OK_PARAM_OK && !h[0])) return 400;
    if (has_header(req, "Origin")) return 403;
    r = ok_req_header(req, "Sec-Fetch-Site", v, sizeof v);
    if (r != OK_PARAM_MISSING && (r != OK_PARAM_OK || (v[0] && strcasecmp(v, "none") && strcasecmp(v, "same-origin"))))
        return 403;
    if (nr->loopback_only && (r = ok_req_header(req, "Host", h, sizeof h)) != OK_PARAM_OK) return 421;
    if (nr->loopback_only && !loopback_authority(h)) return 421;
    if (has_header(req, "Upgrade") || has_header(req, "Trailer")) return 400;
    r = ok_req_header(req, "Content-Encoding", v, sizeof v);
    if (r != OK_PARAM_MISSING && (r != OK_PARAM_OK || (v[0] && strcasecmp(v, "identity")))) return 415;
    r = ok_req_header(req, "Expect", v, sizeof v);
    if (r != OK_PARAM_MISSING && (r != OK_PARAM_OK || (v[0] && strcasecmp(v, "100-continue")))) return 417;
    return 0;
}

/* Root summary with the live ids from the hook. 0, or the hook's status. */
static int root_summary(net_service *s, const net_req *nr, int *can_read, int *can_write)
{
    char(*ids)[33] = NULL;
    size_t n = 0;
    if (!s->h.root_ids) return 500;
    int st = s->h.root_ids(s->h.ctx, &ids, &n);
    if (st != 0) {
        free(ids);
        return st;
    }
    net_acl_root_summary(nr->pol_->acl, &nr->peer, (const char(*)[33])ids, n, can_read, can_write);
    free(ids);
    *can_write = *can_write && nr->writes_ok;
    return 0;
}

int net_share_authorize(const net_req *nr, const char *top, int mutation, net_auth *out)
{
    net_auth tmp;
    if (!out) out = &tmp;
    memset(out, 0, sizeof *out);
    net_service *s = nr->inst_->svc;
    const net_policy *p = nr->pol_;
    int root = !top || !top[0];
    if (nr->kind != NET_SHARE) return 403;
    if (!p->acl) {
        int w = p->writable && nr->writes_ok;
        out->access = w ? NET_RW : NET_RO;
        if (mutation && !w) return 405; /* Go ServeHTTP: before decoding the path */
        out->root_rw = w;
        if (!root && s->h.resolve_top) {
            int st = s->h.resolve_top(s->h.ctx, top, &out->top);
            if (st == 0) out->has_top = 1;
            else if (st != 404) return st;
        }
        return 0;
    }
    if (!nr->has_peer || !net_acl_may_access_any(p->acl, &nr->peer)) return 403;
    net_access def = clamp(nr, net_acl_eval(p->acl, &nr->peer, "*"));
    int can_read, can_write, st;
    if (root) {
        if ((st = root_summary(s, nr, &can_read, &can_write)) != 0) return def == NET_NONE ? 403 : st;
        if (!can_read) return 403;
        out->access = can_write ? NET_RW : NET_RO;
        if (mutation && def != NET_RW) return 403;
        out->root_rw = def == NET_RW;
        return 0;
    }
    net_top t;
    memset(&t, 0, sizeof t);
    st = s->h.resolve_top ? s->h.resolve_top(s->h.ctx, top, &t) : 500;
    if (st == 0) {
        out->has_top = 1;
        out->top = t;
        net_access l = clamp(nr, net_acl_eval(p->acl, &nr->peer, t.id));
        out->access = l;
        if (l == NET_NONE || (mutation && l != NET_RW)) return 403;
        return 0;
    }
    if (st != 404) return t.is_pool && def == NET_NONE ? 403 : st; /* Go: a pool error hides behind 403 */
    if ((st = root_summary(s, nr, &can_read, &can_write)) != 0) return def == NET_NONE ? 403 : st;
    if (!can_read) return 403;
    if (mutation && def != NET_RW) return 403;
    out->access = can_write ? NET_RW : NET_RO;
    return 0;
}

int net_req_for_test(net_service *s, net_kind kind, const net_ip *peer, int writes_ok, net_req *out)
{
    memset(out, 0, sizeof *out);
    pthread_mutex_lock(&s->mu);
    net_inst *i = kind == NET_USER ? s->user.active : s->share.active;
    net_policy *pol = i ? pol_ref(i->pol) : NULL;
    pthread_mutex_unlock(&s->mu);
    if (!i) return -1;
    out->kind = kind;
    out->pol_ = pol;
    out->inst_ = i;
    out->port = i->port;
    out->loopback_only = i->loopback;
    out->writes_ok = writes_ok;
    out->max_upload_bytes = pol->ucfg.max_upload_bytes;
    if (peer && peer->valid) {
        out->has_peer = 1;
        out->peer = net_ip_unmap(*peer);
    }
    return 0;
}

void net_req_release(net_req *nr)
{
    if (nr && nr->pol_) pol_unref((net_policy *)nr->pol_);
    if (nr) nr->pol_ = NULL;
}

/* ---- status views ------------------------------------------------------------------------------- */

static void status_locked(net_service *s, net_kind k, int writes_ok, app_buf *b)
{
    slot *sl = k == NET_USER ? &s->user : &s->share;
    net_inst *i = sl->active;
    if (k == NET_SHARE) {
        if (i) {
            app_buf_printf(b, "{\"acl_rules\":%zu,\"backend\":\"native\",", net_acl_len(i->pol->acl));
        } else {
            app_buf_puts(b, "{\"backend\":null,");
        }
    } else {
        app_buf_puts(b, "{");
    }
    app_buf_puts(b, "\"error\":");
    if (sl->last_error[0]) net_json_str(b, sl->last_error, strlen(sl->last_error));
    else app_buf_puts(b, "null");
    if (i) {
        app_buf_puts(b, ",\"host\":");
        net_json_str(b, i->host, strlen(i->host));
        app_buf_printf(b, ",\"port\":%u", i->port);
    }
    app_buf_printf(b, ",\"running\":%s", i ? "true" : "false");
    if (k == NET_SHARE && i) {
        const net_policy *p = i->pol;
        int w = (p->acl ? net_acl_has_any_write(p->acl) : p->writable) && writes_ok;
        app_buf_printf(b, ",\"writable\":%s", w ? "true" : "false");
    }
    app_buf_puts(b, "}");
}

void net_status_json(net_service *s, net_kind kind, app_buf *b)
{
    int writes_ok = !s->h.writes_possible || s->h.writes_possible(s->h.ctx) == 1; /* outside s->mu */
    pthread_mutex_lock(&s->mu);
    status_locked(s, kind, writes_ok, b);
    pthread_mutex_unlock(&s->mu);
}

void net_notice_json(net_service *s, app_buf *b)
{
    pthread_mutex_lock(&s->mu);
    if (s->notice) net_json_str(b, s->notice, strlen(s->notice));
    else app_buf_puts(b, "null");
    pthread_mutex_unlock(&s->mu);
}

long long net_service_user_max_upload(net_service *s)
{
    if (!s) return NET_DEFAULT_MAX_UPLOAD;
    pthread_mutex_lock(&s->mu);
    long long v = s->user_max_upload;
    pthread_mutex_unlock(&s->mu);
    return v > 0 ? v : NET_DEFAULT_MAX_UPLOAD;
}

int net_service_has_user_config(net_service *s)
{
    if (!s) return 0;
    pthread_mutex_lock(&s->mu);
    int v = s->has_user_config;
    pthread_mutex_unlock(&s->mu);
    return v;
}

/* ---- lifecycle -------------------------------------------------------------------------------------- */

/* Native rule on top of Go's validation: a listener binds one specific address, never a wildcard. */
static int refuse_wildcard(const char *host, const char *what, net_err *err)
{
    net_ip ip;
    if (net_ip_parse(host, strlen(host), &ip) != 0 || !net_ip_is_unspecified(&ip)) return 0;
    snprintf(err->code, sizeof err->code, "invalid_argument");
    snprintf(err->msg, sizeof err->msg, "wildcard bind is not allowed for the %s; pick loopback or a specific LAN IP", what);
    return -1;
}

static net_policy *user_policy(net_service *s, const net_listener_cfg *c)
{
    net_policy *p = pol_new(s, NET_USER);
    if (p && net_listener_cfg_copy(&p->ucfg, c) != 0) {
        free(p);
        return NULL;
    }
    return p;
}

static net_policy *share_policy(net_service *s, const net_share_cfg *c)
{
    net_policy *p = pol_new(s, NET_SHARE);
    char e[700];
    if (!p) return NULL;
    p->writable = c->writable;
    net_listener_default(&p->ucfg);
    if (net_acl_parse(c->acl, c->n_acl, &p->acl, e, sizeof e) != 0) {
        free(p);
        return NULL;
    }
    return p;
}

static void log_listening(const net_inst *i)
{
    if (i->kind == NET_USER)
        fprintf(stderr, "okdisk-native: INFO listener: user API listening on http://%s:%u\n", i->host, i->port);
    else
        fprintf(stderr, "okdisk-native: INFO share: WebDAV share listening on http://%s:%u/ (writable=%s, acl_rules=%zu)\n",
                i->host, i->port,
                (i->pol->acl ? net_acl_has_any_write(i->pol->acl) : i->pol->writable) ? "true" : "false",
                net_acl_len(i->pol->acl));
}

static void start_user(net_service *s)
{
    net_listener_cfg c;
    net_err e;
    if (net_listener_cfg_copy(&c, &s->cfg.data.user) != 0) {
        slot_error(s, &s->user, "out of memory");
        return;
    }
    if (net_validate_listener(&c, s->admin_port, &e) != 0 || refuse_wildcard(c.host, "user listener", &e) != 0) {
        slot_error(s, &s->user, e.msg);
        fprintf(stderr, "okdisk-native: ERROR listener: user listener not started: %s\n", e.msg);
        net_listener_cfg_free(&c);
        return;
    }
    if (c.enabled) {
        net_policy *p = user_policy(s, &c);
        net_inst *i = p ? inst_open(s, NET_USER, c.host, c.port, p, &e) : NULL;
        if (!p) snprintf(e.msg, sizeof e.msg, "out of memory");
        if (!i) {
            slot_error(s, &s->user, e.msg);
            fprintf(stderr, "okdisk-native: ERROR listener: user listener not started: %s\n", e.msg);
            net_listener_cfg_free(&c);
            return;
        }
        log_listening(i);
        pthread_mutex_lock(&s->mu);
        s->user.active = i;
        pthread_mutex_unlock(&s->mu);
    }
    slot_error(s, &s->user, "");
    net_listener_cfg_free(&c);
}

static void start_share(net_service *s)
{
    net_share_cfg c;
    net_err e;
    if (net_share_cfg_copy(&c, &s->cfg.data.share) != 0) {
        slot_error(s, &s->share, "out of memory");
        return;
    }
    if (!c.backend[0]) strcpy(c.backend, "native"); /* Config.Share() */
    if (net_validate_share(&c, s->admin_port, NULL, &e) != 0) {
        slot_error(s, &s->share, e.msg);
        fprintf(stderr, "okdisk-native: ERROR share: share not started: %s\n", e.msg);
        net_share_cfg_free(&c);
        return;
    }
    if (c.enabled) {
        net_policy *p = share_policy(s, &c);
        net_inst *i = p ? inst_open(s, NET_SHARE, c.host, c.port, p, &e) : NULL;
        if (!p) snprintf(e.msg, sizeof e.msg, "out of memory");
        if (!i) {
            slot_error(s, &s->share, e.msg);
            fprintf(stderr, "okdisk-native: ERROR share: share not started: %s\n", e.msg);
            net_share_cfg_free(&c);
            return;
        }
        log_listening(i);
        pthread_mutex_lock(&s->mu);
        s->share.active = i;
        pthread_mutex_unlock(&s->mu);
    }
    slot_error(s, &s->share, "");
    net_share_cfg_free(&c);
}

int net_service_open(net_service **out, const net_options *o, const net_hooks *h, char *why, size_t cap)
{
    *out = NULL;
    net_service *s = calloc(1, sizeof *s);
    if (!s) {
        snprintf(why, cap, "out of memory");
        return -1;
    }
    s->o = *o;
    if (h) s->h = *h;
    if (net_config_open(&s->cfg, o->service_dir, why, cap) != 0) {
        free(s);
        return -1;
    }
    pthread_mutex_init(&s->mu, NULL);
    pthread_mutex_init(&s->apply_mu, NULL);
    s->notice = s->cfg.data.notice && s->cfg.data.notice[0] ? strdup(s->cfg.data.notice) : NULL;
    s->user_max_upload =
        s->cfg.data.user.max_upload_bytes > 0 ? s->cfg.data.user.max_upload_bytes : NET_DEFAULT_MAX_UPLOAD;
    s->has_user_config = s->cfg.has_file;
    *out = s;
    return 0;
}

void net_service_start(net_service *s, unsigned admin_port)
{
    pthread_mutex_lock(&s->apply_mu);
    if (!s->started && !is_closing(s)) {
        s->started = 1;
        s->admin_port = admin_port;
        start_user(s);
        start_share(s);
    }
    pthread_mutex_unlock(&s->apply_mu);
}

void net_service_drain(net_service *s)
{
    pthread_mutex_lock(&s->mu);
    s->closing = 1;
    pthread_mutex_unlock(&s->mu);
}

void net_service_close(net_service *s)
{
    if (!s) return;
    net_service_drain(s);
    pthread_mutex_lock(&s->apply_mu);
    net_inst *u = slot_detach(s, &s->user), *sh = slot_detach(s, &s->share);
    inst_close(u);
    inst_close(sh);
    pthread_mutex_unlock(&s->apply_mu);
    net_config_close(&s->cfg);
    free(s->notice);
    pthread_mutex_destroy(&s->mu);
    pthread_mutex_destroy(&s->apply_mu);
    free(s);
}

/* ---- admin routes ------------------------------------------------------------------------------------ */

/* Go ReadJSONBody(r, true) with UseNumber. NULL + reply set (*rc) on refusal; an empty body is {}. */
static app_jv *read_body(const ok_request *req, ok_response *res, int *rc)
{
    char ct[HDR];
    size_t n = ok_req_body_size(req);
    *rc = 0;
    if (has_header(req, "Transfer-Encoding")) {
        *rc = err_reply(res, 411, "length_required", "Transfer-Encoding is not accepted; send Content-Length", 0);
        return NULL;
    }
    if (n == 0) return app_json_parse_all("{}", 2);
    if (n > NET_JSON_BODY_MAX) {
        *rc = err_reply(res, 413, "too_large", "JSON body too large", 0);
        return NULL;
    }
    if (ok_req_header(req, "Content-Type", ct, sizeof ct) != OK_PARAM_OK) ct[0] = 0;
    char *semi = strchr(ct, ';');
    if (semi) *semi = 0;
    size_t cl;
    const char *t = net_trim_space(ct, strlen(ct), &cl);
    if (cl != 16 || strncasecmp(t, "application/json", 16)) {
        *rc = err_reply(res, 415, "unsupported_media_type", "Content-Type must be application/json", 0);
        return NULL;
    }
    char *buf = malloc(n);
    int fd = ok_req_body_fd(req);
    size_t got = 0;
    while (buf && fd >= 0 && got < n) {
        ssize_t r = pread(fd, buf + got, n - got, (off_t)got);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) break;
        got += (size_t)r;
    }
    if (!buf || got != n) {
        free(buf);
        *rc = buf ? err_reply(res, 400, "invalid_json", "truncated request body", 0) : -1;
        return NULL;
    }
    app_jv *v = app_json_parse_all(buf, n);
    free(buf);
    if (!v || v->type != 'o') {
        app_json_free(v);
        *rc = err_reply(res, 400, "invalid_json", "request body must be a JSON object", 0);
        return NULL;
    }
    return v;
}

static int send_buf(ok_response *res, app_buf *b)
{
    int rc = b->failed ? -1 : app_json_n(res, 200, b->p, b->len);
    app_buf_free(b);
    return rc;
}

/* Go AdminServer.listenerView: keys sorted as encoding/json sorts a map. */
static int listener_view(net_service *s, ok_response *res)
{
    app_buf b = {0};
    app_buf_puts(&b, "{\"config\":");
    net_listener_cfg_json(&b, &s->cfg.data.user);
    app_buf_puts(&b, ",\"migration_error\":");
    if (s->cfg.migration_error) net_json_str(&b, s->cfg.migration_error, strlen(s->cfg.migration_error));
    else app_buf_puts(&b, "null");
    app_buf_puts(&b, ",\"notice\":");
    net_notice_json(s, &b);
    app_buf_puts(&b, ",\"status\":");
    net_status_json(s, NET_USER, &b);
    app_buf_puts(&b, "}");
    return send_buf(res, &b);
}

static int share_view(net_service *s, ok_response *res)
{
    app_buf b = {0};
    app_buf_puts(&b, "{\"config\":");
    net_share_cfg_json(&b, &s->cfg.data.share);
    app_buf_puts(&b, ",\"status\":");
    net_status_json(s, NET_SHARE, &b);
    app_buf_puts(&b, "}");
    return send_buf(res, &b);
}

static int lerr_reply(ok_response *res, const net_err *e)
{
    return err_reply(res, 400, e->code, e->msg, 0);
}

/* Go UserListener.Apply. apply_mu held. */
static int apply_listener(net_service *s, const app_jv *body, ok_response *res)
{
    net_listener_cfg c;
    net_err e;
    char why[sizeof e.msg];
    if (is_closing(s)) return lerr_reply(res, &(net_err){"shutting_down", "the service is shutting down"});
    if (net_validate_listener_map(body, s->admin_port, &c, &e) != 0) return lerr_reply(res, &e);
    if (refuse_wildcard(c.host, "user listener", &e) != 0) {
        net_listener_cfg_free(&c);
        return lerr_reply(res, &e);
    }
#define PERSIST_FAILED()                                                                           \
    do {                                                                                           \
        snprintf(e.code, sizeof e.code, "persist_failed");                                         \
        snprintf(e.msg, sizeof e.msg, "%s", why);                                                  \
    } while (0)
    int rc;
    if (!c.enabled) {
        if (net_config_set_listener(&s->cfg, &c, why, sizeof why) != 0) {
            PERSIST_FAILED();
            rc = lerr_reply(res, &e);
        } else {
            refresh_notice(s);
            refresh_user_config(s);
            inst_close(slot_detach(s, &s->user));
            slot_error(s, &s->user, "");
            rc = listener_view(s, res);
        }
        net_listener_cfg_free(&c);
        return rc;
    }
    pthread_mutex_lock(&s->mu);
    net_inst *cur = s->user.active;
    int same = cur && !strcmp(cur->host, c.host) && cur->port == (unsigned)c.port;
    size_t cur_cap = cur ? cur->max_upload : 0;
    pthread_mutex_unlock(&s->mu);
    if (same) {
        net_policy *p = user_policy(s, &c);
        size_t want_cap = p ? spool_cap_for(s, NET_USER, p) : 0;
        if (!p) rc = -1;
        else if (net_config_set_listener(&s->cfg, &c, why, sizeof why) != 0) {
            pol_unref(p);
            PERSIST_FAILED();
            rc = lerr_reply(res, &e);
        } else if (want_cap == cur_cap) {
            refresh_notice(s);
            refresh_user_config(s);
            pthread_mutex_lock(&s->mu);
            p->host_loopback = cur->loopback;
            net_policy *old = cur->pol;
            cur->pol = p;
            snprintf(s->user.last_error, sizeof s->user.last_error, "%s", "");
            pthread_mutex_unlock(&s->mu);
            pol_unref(old);
            rc = listener_view(s, res);
        } else {
            refresh_notice(s);
            refresh_user_config(s);
            inst_close(slot_detach(s, &s->user));
            net_inst *ni = inst_open(s, NET_USER, c.host, c.port, p, &e);
            if (!ni) {
                slot_error(s, &s->user, e.msg);
                rc = lerr_reply(res, &e);
            } else {
                log_listening(ni);
                pthread_mutex_lock(&s->mu);
                s->user.active = ni;
                s->user.last_error[0] = 0;
                pthread_mutex_unlock(&s->mu);
                rc = listener_view(s, res);
            }
        }
        net_listener_cfg_free(&c);
        return rc;
    }
    net_policy *p = user_policy(s, &c);
    net_inst *ni = p ? inst_open(s, NET_USER, c.host, c.port, p, &e) : NULL;
    if (!ni) {
        net_listener_cfg_free(&c);
        return p ? lerr_reply(res, &e) : -1;
    }
    if (net_config_set_listener(&s->cfg, &c, why, sizeof why) != 0) {
        pthread_mutex_lock(&s->mu);
        ni->retired = 1;
        pthread_mutex_unlock(&s->mu);
        inst_close(ni);
        PERSIST_FAILED();
        net_listener_cfg_free(&c);
        return lerr_reply(res, &e);
    }
    refresh_notice(s);
    refresh_user_config(s);
    net_inst *old = slot_detach(s, &s->user);
    log_listening(ni);
    pthread_mutex_lock(&s->mu);
    s->user.active = ni;
    s->user.last_error[0] = 0;
    pthread_mutex_unlock(&s->mu);
    inst_close(old);
    net_listener_cfg_free(&c);
    return listener_view(s, res);
}

/* Go ShareListener.View(update). apply_mu held. */
static int apply_share(net_service *s, const app_jv *body, ok_response *res)
{
    net_share_cfg c;
    net_err e;
    char why[sizeof e.msg];
    if (is_closing(s)) return lerr_reply(res, &(net_err){"shutting_down", "the service is shutting down"});
    if (net_validate_share_map(body, s->admin_port, &c, &e) != 0) return lerr_reply(res, &e);
    int rc = 0;
    if (!c.enabled) {
        if (net_config_set_share(&s->cfg, &c, why, sizeof why) != 0) {
            PERSIST_FAILED();
            rc = lerr_reply(res, &e);
        } else {
            net_inst *old = slot_detach(s, &s->share);
            slot_error(s, &s->share, "");
            inst_close(old);
            rc = share_view(s, res);
        }
        net_share_cfg_free(&c);
        return rc;
    }
    pthread_mutex_lock(&s->mu);
    net_inst *cur = s->share.active;
    int same = cur && !strcmp(cur->host, c.host) && cur->port == (unsigned)c.port;
    pthread_mutex_unlock(&s->mu);
    if (same) {
        net_policy *p = share_policy(s, &c);
        if (!p) rc = -1;
        else if (net_config_set_share(&s->cfg, &c, why, sizeof why) != 0) {
            pol_unref(p);
            PERSIST_FAILED();
            rc = lerr_reply(res, &e);
        } else {
            pthread_mutex_lock(&s->mu);
            net_policy *old = cur->pol;
            /* SetPolicy: an identical policy keeps its generation (in-flight writes stay valid) */
            if (old->writable == p->writable && net_acl_equal(old->acl, p->acl)) {
                pthread_mutex_unlock(&s->mu);
                pol_unref(p);
            } else {
                p->host_loopback = cur->loopback;
                cur->pol = p;
                pthread_mutex_unlock(&s->mu);
                pol_unref(old);
            }
            slot_error(s, &s->share, "");
            rc = share_view(s, res);
        }
        net_share_cfg_free(&c);
        return rc;
    }
    net_policy *p = share_policy(s, &c);
    net_inst *ni = p ? inst_open(s, NET_SHARE, c.host, c.port, p, &e) : NULL;
    if (!ni) {
        net_share_cfg_free(&c);
        return p ? lerr_reply(res, &e) : -1;
    }
    if (net_config_set_share(&s->cfg, &c, why, sizeof why) != 0) {
        pthread_mutex_lock(&s->mu);
        ni->retired = 1;
        pthread_mutex_unlock(&s->mu);
        inst_close(ni);
        PERSIST_FAILED();
        net_share_cfg_free(&c);
        return lerr_reply(res, &e);
    }
    net_inst *old = slot_detach(s, &s->share);
    log_listening(ni);
    pthread_mutex_lock(&s->mu);
    s->share.active = ni;
    s->share.last_error[0] = 0;
    pthread_mutex_unlock(&s->mu);
    inst_close(old);
    net_share_cfg_free(&c);
    return share_view(s, res);
#undef PERSIST_FAILED
}

int net_admin_handle(net_service *s, const ok_request *req, ok_response *res)
{
    const char *p = ok_req_path(req), *m = ok_req_method(req);
    int user = !strcmp(p, "/api/listener"), share = !strcmp(p, "/api/share");
    if (!user && !share) return 1;
    int get = !strcmp(m, "GET"), put = !strcmp(m, "PUT"), rc;
    app_jv *body = NULL;
    if (put || !strcmp(m, "POST")) { /* admin.go reads the body of every POST/PUT before routing */
        if (!(body = read_body(req, res, &rc))) return rc;
    }
    if (!get && !put) {
        app_json_free(body);
        return err_reply(res, 404, "not_found", "not_found", 0);
    }
    pthread_mutex_lock(&s->apply_mu);
    if (get) rc = user ? listener_view(s, res) : share_view(s, res);
    else rc = user ? apply_listener(s, body, res) : apply_share(s, body, res);
    pthread_mutex_unlock(&s->apply_mu);
    app_json_free(body);
    return rc;
}
