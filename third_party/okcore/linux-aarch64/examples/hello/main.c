/* hello: OkCore demo. Prints its URL as the first stdout line, then serves
 * the embedded web assets plus /api/hello and /api/status until SIGINT/SIGTERM.
 *
 *   hello [--port N]      (default: ephemeral port on 127.0.0.1)
 */
#include <ok/ok.h>

#include "assets.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define NAME_MAX_BYTES 80

static int api_hello(const ok_request *req, ok_response *res, void *user)
{
    char name[NAME_MAX_BYTES + 1], msg[sizeof name + 16];
    size_t len = 0;
    (void)user;
    switch (ok_req_param(req, "name", name, sizeof name, &len)) {
    case OK_PARAM_OK: break;
    case OK_PARAM_MISSING: break;
    case OK_PARAM_TOO_LONG: return ok_res_error(res, 400, "name too long");
    default: return ok_res_error(res, 400, "invalid name");
    }
    snprintf(msg, sizeof msg, "Hello, %s!", len ? name : "World");
    {
        ok_json_field f[] = { OK_JSON_STR("message", msg), OK_JSON_STR("version", OK_VERSION) };
        return ok_res_json(res, 200, f, OK_COUNTOF(f));
    }
}

static int api_status(const ok_request *req, ok_response *res, void *user)
{
    ok_json_field f[] = { OK_JSON_BOOLEAN("ok", 1), OK_JSON_STR("version", OK_VERSION) };
    (void)req;
    (void)user;
    return ok_res_json(res, 200, f, OK_COUNTOF(f));
}

static int usage(void)
{
    fprintf(stderr, "usage: hello [--port N]   (N in 0..65535, 0 = ephemeral)\n");
    return 2;
}

int main(int argc, char **argv)
{
    static const ok_route routes[] = {
        { "/api/hello", api_hello },
        { "/api/status", api_status },
    };
    ok_config cfg;
    ok_app *app;
    int rc;

    memset(&cfg, 0, sizeof cfg);
    for (int i = 1; i < argc; i++) {
        if (strcmp(argv[i], "--port") == 0 && i + 1 < argc) {
            char *end;
            unsigned long v;
            const char *s = argv[++i];
            errno = 0;
            v = strtoul(s, &end, 10);
            if (s[0] < '0' || s[0] > '9' || *end || errno || v > 65535) return usage();
            cfg.port = (unsigned)v;
        } else {
            return usage();
        }
    }
    cfg.routes = routes;
    cfg.route_count = OK_COUNTOF(routes);
    cfg.assets = ok_embedded_assets;
    cfg.asset_count = OK_EMBEDDED_ASSET_COUNT;

    if (!(app = ok_app_open(&cfg))) {
        fprintf(stderr, "hello: cannot listen on 127.0.0.1:%u: %s\n", cfg.port, strerror(errno));
        return 1;
    }
    if (ok_app_stop_on_signals(app) != 0) {
        fprintf(stderr, "hello: cannot install signal handlers: %s\n", strerror(errno));
        ok_app_free(app);
        return 1;
    }
    if (printf("http://127.0.0.1:%u/\n", ok_app_port(app)) < 0 || fflush(stdout) != 0) {
        ok_app_free(app);
        return 1;
    }
    rc = ok_app_run(app);
    if (rc != 0) fprintf(stderr, "hello: server error: %s\n", strerror(errno));
    ok_app_free(app);
    return rc == 0 ? 0 : 1;
}
