/* net_wire.c - the hooks that connect net_service (the user API listener and the WebDAV share of
 * service.json, LISTENERS.md) to the daemon's modules, and the /api/status members they own.
 *
 *   user listener  /v1/... only (net_service already answered draining, OPTIONS,
 *                  Transfer-Encoding, Host/allowed_hosts, Origin, Sec-Fetch-Site): the layout
 *                  re-check, then pool_handle (shared directories) and files_handle with the
 *                  request bound to the thread (app.h app_user_listener_enter: no loopback-only
 *                  Host rule, writes by the listener's policy, live max_upload_bytes via
 *                  app_transfer_limit). Never /api, /admin or UI files: net_service passes only "/v1/".
 *   share          the layout re-check, then dav_handle_share (dav.c: WebDAV at "/" and
 *                  /_okdisk/v1/<op>, with net_share_guard / net_share_authorize / ACL).
 *   writes         fixture: the fixture opt-in (app_writes_enabled); existing: 1 (okdiskd's
 *                  listeners write when service.json says so).
 *   ACL lookups    resolve_top: a plain top-level directory first (a plain name wins, Go
 *                  ServedNames), then a served shared directory; root_ids: plain directories and
 *                  served shared directories (never members).
 *
 * Every storage change made here takes a->data_mu inside the module that makes it (files.c,
 * dav.c, pool.c), the same lock the admin site uses: one lock order across all interfaces. */
#include "app.h"
#include "dav_engine.h"
#include "net_service.h"
#include "pool_api.h"

#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

int dav_handle_share(app *a, const net_req *nr, const ok_request *req, ok_response *res);

/* 0 = layout fine; 1 = refused (reply set); -1. */
static int layout(app *a, ok_response *res, int json)
{
    char why[PATH_MAX + 160];
    if (app_check_fixture(a, 0, why, sizeof why) == 0) return 0;
    fprintf(stderr, "okdisk-native: listener request refused: %s\n", why);
    if (!json) return ok_res_empty(res, 503) ? -1 : 1;
    /* the reason may name local paths: not sent to a network client */
    return app_error(res, 503, a->existing ? "layout_invalid" : "fixture_invalid", "the service layout changed; see the log")
               ? -1 : 1;
}

static int user_handle(void *ctx, const net_req *nr, const ok_request *req, ok_response *res)
{
    app *a = ctx;
    int rc = layout(a, res, 1);
    if (rc) return rc < 0 ? -1 : 0;
    /* File handlers (pool.c, pool_write.c, files.c) enforce nr->max_upload_bytes via
     * app_transfer_limit(a) on file transfers/writes/resizes while keeping JSON endpoints on
     * their own 64 KiB / 1 MiB limits. */
    app_user_listener_enter(nr);
#ifdef NATIVE_HAVE_POOL
    rc = pool_handle(a, req, res);
#else
    rc = 1;
#endif
#ifdef NATIVE_HAVE_FILES
    if (rc == 1) rc = files_handle(a, req, res);
#endif
    app_user_listener_leave();
    return rc;
}

static int share_handle(void *ctx, const net_req *nr, const ok_request *req, ok_response *res)
{
    app *a = ctx;
#ifdef NATIVE_HAVE_DAV
    int rc = layout(a, res, 0);
    if (rc) return rc < 0 ? -1 : 0;
    return dav_handle_share(a, nr, req, res);
#else
    (void)a, (void)nr, (void)req;
    return ok_res_empty(res, 404) ? -1 : 0;
#endif
}

static int writes_possible(void *ctx)
{
    app *a = ctx;
    return a->existing ? 1 : app_writes_enabled(a);
}

static int resolve_top(void *ctx, const char *top, net_top *out)
{
    app *a = ctx;
    de_err e;
    char id[33];
    memset(out, 0, sizeof *out);
    if (de_find_dir(a, top, id, &e) == 0) {
        memcpy(out->id, id, 33);
        return 0;
    }
    if (strcmp(e.code, "not_found") != 0) return de_http_read(e.code);
#ifdef NATIVE_HAVE_POOL
    int f = pool_share_find(top, id);
    if (f < 0) {
        out->is_pool = 1;
        return 500;
    }
    if (f == 1) {
        out->is_pool = 1;
        memcpy(out->id, id, 33);
        return 0;
    }
#endif
    return 404;
}

static int root_ids(void *ctx, char (**ids)[33], size_t *n)
{
    app *a = ctx;
    de_dir *d = NULL;
    size_t nd = 0, np = 0;
    de_err e;
    *ids = NULL;
    *n = 0;
    if (de_dirs(a, &d, &nd, &e) != 0) return de_http_read(e.code);
    pool_served *p = NULL;
#ifdef NATIVE_HAVE_POOL
    if (pool_share_served(&p, &np) != 0) np = 0, p = NULL; /* Go: no registry, plain ids only */
#endif
    char (*v)[33] = calloc(nd + np + 1, sizeof *v);
    if (!v) {
        free(d);
        free(p);
        return 500;
    }
    for (size_t i = 0; i < nd; i++) memcpy(v[i], d[i].id, 33);
    for (size_t i = 0; i < np; i++) memcpy(v[nd + i], p[i].id, 33);
    free(d);
    free(p);
    *ids = v;
    *n = nd + np;
    return 0;
}

static size_t clamp_ok_upload(unsigned long long n)
{
    unsigned long long cap = (unsigned long long)OK_MAX_UPLOAD;
    if (n == 0 || n > cap) n = cap;
    return (size_t)n;
}

int net_wire_open(app *a, unsigned cli_timeout_ms, char *why, size_t cap)
{
    net_hooks h = { .ctx = a, .user_handle = user_handle, .share_handle = share_handle,
                    .writes_possible = writes_possible, .resolve_top = resolve_top, .root_ids = root_ids };
    unsigned long long ucap =
        !a->existing && a->explicit_max_upload && a->host_max_upload > 0 ? (unsigned long long)a->host_max_upload
                                                                         : (unsigned long long)app_max_temp_bytes(a);
    net_options o = {
        .service_dir = a->service,
        .workers = 4,
        .timeout_ms = cli_timeout_ms,
        .user_max_upload = clamp_ok_upload(ucap),
        .share_max_upload = clamp_ok_upload((unsigned long long)app_share_max_bytes(a)),
    };
    return net_service_open(&a->net, &o, &h, why, cap);
}

void app_service_status_json(app *a, int which, app_buf *b)
{
    char *s = NULL;
    switch (which) {
    case 'l':
    case 's':
        if (a->net) net_status_json(a->net, which == 'l' ? NET_USER : NET_SHARE, b);
        else app_buf_puts(b, which == 'l' ? "{\"error\":null,\"running\":false}" : "{\"backend\":null,\"error\":null,\"running\":false}");
        return;
    case 'n':
        if (a->net) net_notice_json(a->net, b);
        else app_buf_puts(b, "null");
        return;
#ifdef NATIVE_HAVE_POOL
    case 'r': s = pool_status_registry_json(); break;
    case 'j': s = pool_status_journal_json(); break;
#endif
    default: break;
    }
    app_buf_puts(b, s ? s : "null");
    free(s);
}
