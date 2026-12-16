/* pool_testroutes.c - test-only routes of the shared-directory module (built only with
 * -DOKDISK_POOL_TEST_ROUTES; the production daemon has none of them).
 *
 * native/tests/pool_compat.sh builds a daemon variant with this flag to exercise the entry points
 * pool_api.h offers admin.c (status/insights grouping, bin rows, restore, purge, empty, browse,
 * plain-name check) before admin.c calls them. Each route follows the Go handler it stands in for
 * (linux/server/admin.go apiStatus, apiInsights, handleBinList, handleBinBrowse,
 * handleBinMutation, apiMkdir's name check), so it is also the reference for that integration:
 *
 *   GET  /api/pools/_test/status          {"service":{"pool_registry":..,"pool_journal":..},"core":<grouped status>}
 *   GET  /api/pools/_test/insights        {"core":<grouped insights>}
 *   GET  /api/pools/_test/bin             {"items":[...]}
 *   GET  /api/pools/_test/bin/<id>/browse[?path=P]
 *   POST /api/pools/_test/bin/restore {"id","name"?}, /purge {"id","confirm"}, /empty {"confirm"}
 *   POST /api/pools/_test/plain-name {"name"}   200 {"ok":true} or the refusal */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_api.h"
#include "pool_int.h"

#ifdef OKDISK_POOL_TEST_ROUTES

#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

static int send(ok_response *res, int status, char *json)
{
    if (!json) return app_error(res, 500, "internal_error", "out of memory") == 0 ? 0 : -1;
    int rc = app_json(res, status, json);
    free(json);
    return rc == 0 ? 0 : -1;
}

/* A core command's object re-encoded, or its error as the core's payload. */
static int core_reply(ok_response *res, const char *const args[])
{
    pcli_res r;
    perr e = { 0 };
    if (core_run(&r, args) != 0) {
        perr_cli(&e, &r, args[0]);
        pcli_free(&r);
        int status = e.status ? e.status : 500;
        int rc = app_error(res, status, e.code[0] ? e.code : "cli_failed", e.msg) == 0 ? 0 : -1;
        perr_clear(&e);
        return rc;
    }
    pj_buf b;
    pb_init(&b);
    pb_val(&b, r.doc);
    pcli_free(&r);
    return send(res, 200, pb_take(&b, NULL));
}

static char *core_text(const char *cmd, pcli_res *r)
{
    const char *args[] = { cmd, NULL };
    if (core_run(r, args) != 0) return NULL;
    pj_buf b;
    pb_init(&b);
    pb_val(&b, r->doc);
    return pb_take(&b, NULL);
}

static pj_val *body_of(const ok_request *req)
{
    int fd = ok_req_body_fd(req);
    long long n = ok_req_body_size(req);
    if (fd < 0 || n <= 0 || n > 65536) return NULL;
    char *buf = malloc((size_t)n + 1);
    if (!buf) return NULL;
    ssize_t got = 0;
    while (got < n) {
        ssize_t k = read(fd, buf + got, (size_t)(n - got));
        if (k <= 0) break;
        got += k;
    }
    char err[100];
    pj_val *v = got == n ? pj_parse(buf, (size_t)n, err, sizeof err) : NULL;
    free(buf);
    return v;
}

int pool_test_route(app *a, const ok_request *req, ok_response *res, const char *rest)
{
    const char *method = ok_req_method(req);
    if (!strcmp(rest, "status") && !strcmp(method, "GET")) {
        pcli_res r;
        char *core = core_text("status", &r);
        pcli_free(&r);
        char *grouped = core ? pool_group_status(core, strlen(core)) : NULL;
        char *reg = pool_status_registry_json(), *jr = pool_status_journal_json();
        pj_buf b;
        pb_init(&b);
        pb_s(&b, "{\"service\":{\"pool_registry\":");
        pb_s(&b, reg ? reg : "null");
        pb_s(&b, ",\"pool_journal\":");
        pb_s(&b, jr ? jr : "null");
        pb_s(&b, "},\"core\":");
        pb_s(&b, grouped ? grouped : "null");
        pb_c(&b, '}');
        free(core), free(grouped), free(reg), free(jr);
        return send(res, 200, pb_take(&b, NULL));
    }
    if (!strcmp(rest, "insights") && !strcmp(method, "GET")) {
        pcli_res r;
        char *core = core_text("insights", &r);
        pcli_free(&r);
        char *grouped = core ? pool_group_insights(core, strlen(core)) : NULL;
        pj_buf b;
        pb_init(&b);
        pb_s(&b, "{\"core\":");
        pb_s(&b, grouped ? grouped : "null");
        pb_c(&b, '}');
        free(core), free(grouped);
        return send(res, 200, pb_take(&b, NULL));
    }
    if (!strcmp(rest, "bin") && !strcmp(method, "GET")) {
        pcli_res r;
        char *list = core_text("trash-list", &r);
        pcli_free(&r);
        char *rows = list ? pool_bin_rows(list, strlen(list)) : NULL;
        free(list);
        return send(res, 200, rows);
    }
    if (!strncmp(rest, "bin/", 4) && strlen(rest) > 4 + 7 && !strcmp(rest + strlen(rest) - 7, "/browse") && !strcmp(method, "GET")) {
        char id[200];
        snprintf(id, sizeof id, "%.*s", (int)(strlen(rest) - 4 - 7), rest + 4);
        char path[POOL_MAX_PATH + 1] = "";
        if (ok_req_param(req, "path", path, sizeof path, NULL) != OK_PARAM_OK) path[0] = 0;
        int rc = pool_bin_browse(a, id, path, res);
        if (rc != 1) return rc;
        const char *args[] = { "trash-browse", id, path[0] ? path : NULL, NULL };
        return core_reply(res, args);
    }
    if (!strcmp(method, "POST") && (!strcmp(rest, "bin/restore") || !strcmp(rest, "bin/purge") || !strcmp(rest, "bin/empty"))) {
        pj_val *body = body_of(req);
        const char *op = rest + 4;
        const char *id = body ? pj_str(pj_get(body, "id")) : NULL;
        const char *name = body ? pj_str(pj_get(body, "name")) : NULL;
        int rc;
        if (strcmp(op, "restore") != 0 && !(body && pj_true(pj_get(body, "confirm")))) {
            rc = app_error(res, 400, "confirmation_required", "set confirm: true to permanently delete bin items") == 0 ? 0 : -1;
        } else if (strcmp(op, "empty") != 0 && !id) {
            rc = app_error(res, 400, "invalid_argument", "id (string) is required") == 0 ? 0 : -1;
        } else {
            char cmd[32];
            snprintf(cmd, sizeof cmd, "trash-%s", op);
            pthread_mutex_lock(&a->data_mu);
            if (!strcmp(op, "empty")) {
                int purged = 0;
                rc = pool_bin_empty_prepare(a, res, &purged);
                if (rc == 0) {
                    pcli_res r;
                    const char *args[] = { cmd, NULL };
                    if (core_run(&r, args) == 0) {
                        pool_bin_empty_done();
                        pj_buf b;
                        pb_init(&b);
                        if (purged > 0) {
                            char n[24];
                            snprintf(n, sizeof n, "%d", purged);
                            const char *k[] = { "shared_directories_purged" };
                            const char *v[] = { n };
                            pb_obj_with(&b, r.doc, k, v, 1);
                        } else {
                            pb_val(&b, r.doc);
                        }
                        rc = send(res, 200, pb_take(&b, NULL));
                    } else {
                        rc = app_error(res, 500, r.code, r.msg) == 0 ? 0 : -1;
                    }
                    pcli_free(&r);
                } else if (rc == 1) {
                    rc = 0;
                }
            } else {
                rc = !strcmp(op, "restore") ? pool_bin_restore(a, id, name, res) : pool_bin_purge(a, id, res);
                if (rc == 1) {
                    const char *args[] = { cmd, id, NULL };
                    rc = core_reply(res, args);
                }
            }
            pthread_mutex_unlock(&a->data_mu);
        }
        pj_free(body);
        return rc;
    }
    if (!strcmp(rest, "plain-name") && !strcmp(method, "POST")) {
        pj_val *body = body_of(req);
        const char *name = body ? pj_str(pj_get(body, "name")) : NULL;
        int rc = pool_check_plain_dir_name(name, res);
        pj_free(body);
        if (rc != 0) return rc < 0 ? -1 : 0;
        return send(res, 200, strdup("{\"ok\":true}"));
    }
    return app_error(res, 404, "not_found", "not_found") == 0 ? 0 : -1;
}

#else
typedef int pool_testroutes_empty; /* ISO C needs at least one declaration */
#endif
