/* okdisk-insights: OkCore pilot that serves OKDisk Insights for one pilot-only scratch fixture.
 *
 *   okdisk-insights --fixture ROOT --cli CLI [--cli-timeout-ms N]
 *
 * ROOT must be a fixture made by pilot/fixture.sh: a canonical absolute directory (no symlink in
 * any component), owned by this user, not group/other writable, holding the pilot marker file and
 * the catalog in ROOT/state. CLI is an absolute path to okdiskctl. Neither can come from HTTP.
 *
 * Prints http://127.0.0.1:PORT/ as the first stdout line (ephemeral loopback port), then serves the
 * embedded UI and GET /api/insights until SIGINT/SIGTERM. Every /api/insights request runs
 * `CLI --state ROOT/state insights` and answers 200 with the envelope linux/server/admin.go uses
 * for a catalog without shared directories: {"core":<CLI object>} or {"core_error":{...}}.
 *
 * Request checks follow linux/server/admin.go: Sec-Fetch-Site (checkHostOrigin) on every request,
 * then X-OKDisk-Admin: 1 (checkAdminHeader) on the API; a repeated header of either is refused. The
 * UI assets are served by the fallback handler so they pass the same check. */
#include <ok/ok.h>

#include "assets.h"
#include "jsonv.h"
#include "runcli.h"

#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define FIXTURE_MARKER "/.okdisk-insights-pilot"
#define FIXTURE_MAGIC "okdisk-insights-pilot-fixture 1\n"
#define PILOT_PATH_MAX 1024

#if OK_VERSION_MAJOR != 0 || OK_VERSION_MINOR < 2
#error "the Insights pilot needs the OkCore 0.2 API (workers, ok_req_header, 2 MiB ok_res_bytes)"
#endif
#define PILOT_WORKERS 4 /* handlers (and so the CLI wait) run on OkCore worker threads */
/* Largest payload that fits one ok_res_bytes reply as {"<key>":payload}. The stdout cap is the
 * "core" one; an error payload must also fit the longer "core_error" envelope. */
#define ENVELOPE_MAX(key) (OK_MAX_BYTES - (sizeof "{\"" key "\":}" - 1))
#define CLI_STDOUT_MAX ENVELOPE_MAX("core")
#define CORE_ERROR_MAX ENVELOPE_MAX("core_error")
#define HEADER_MAX 256 /* longer Sec-Fetch-Site / X-OKDisk-Admin values are refused */
#define ADMIN_HEADER "X-OKDisk-Admin"
#define CLI_TIMEOUT_MS_DEFAULT 10000
#define CLI_TIMEOUT_MS_MAX 30000
#define HOST_TIMEOUT_SLACK_MS 5000 /* the host's handler timeout stays above the CLI deadline */
#define ERR_DETAIL_MAX 500         /* stderr tail reported, as linux/server/cli.go */

typedef struct pilot {
    char root[PILOT_PATH_MAX];
    char state[PILOT_PATH_MAX];
    char marker[PILOT_PATH_MAX];
    char cli[PILOT_PATH_MAX];
    unsigned cli_timeout_ms;
    struct stat root_st, state_st; /* identity recorded at startup */
} pilot;

static int fail(char *why, size_t cap, const char *what, const char *path)
{
    snprintf(why, cap, "%s: %s", what, path);
    return -1;
}

/* 1 if path is absolute and canonical ("/" separated names, no "", "." or ".." component, no
 * trailing "/") and no component is a symlink, so nothing in it is ever followed. */
static int canonical_nofollow(const char *path)
{
    char prefix[PILOT_PATH_MAX];
    struct stat st;
    size_t n = strlen(path);
    if (path[0] != '/' || n < 2 || n >= sizeof prefix) return 0;
    for (size_t i = 1; i <= n; i++) {
        if (path[i] != '/' && path[i] != '\0') continue;
        size_t start = i - 1;
        while (start > 0 && path[start] != '/') start--;
        size_t len = i - start - 1;
        if (len == 0 || (len == 1 && path[start + 1] == '.') ||
            (len == 2 && path[start + 1] == '.' && path[start + 2] == '.'))
            return 0;
        memcpy(prefix, path, i);
        prefix[i] = '\0';
        if (lstat(prefix, &st) != 0 || !S_ISDIR(st.st_mode)) return 0;
    }
    return 1;
}

static int private_dir(const char *path, struct stat *st)
{
    return lstat(path, st) == 0 && S_ISDIR(st->st_mode) && st->st_uid == geteuid() &&
           (st->st_mode & (S_IWGRP | S_IWOTH)) == 0;
}

/* Checks the fixture; on the first call records its identity, later calls require the same
 * directories (so a swapped-in directory or symlink is refused, not followed). */
static int check_fixture(pilot *p, int first, char *why, size_t cap)
{
    struct stat rs, ss, ms;
    char magic[sizeof FIXTURE_MAGIC];
    if (!canonical_nofollow(p->root))
        return fail(why, cap, "fixture root is not a canonical path without symlinks", p->root);
    if (!private_dir(p->root, &rs))
        return fail(why, cap, "fixture root is not a private directory owned by this user", p->root);
    if (!private_dir(p->state, &ss))
        return fail(why, cap, "fixture state is not a private directory owned by this user", p->state);
    int fd = open(p->marker, O_RDONLY | O_NOFOLLOW | O_NONBLOCK);
    if (fd < 0) return fail(why, cap, "not a pilot fixture (missing marker)", p->marker);
    fcntl(fd, F_SETFD, FD_CLOEXEC);
    ssize_t n = -1;
    if (fstat(fd, &ms) == 0 && S_ISREG(ms.st_mode) && ms.st_size == (off_t)(sizeof magic - 1))
        n = read(fd, magic, sizeof magic);
    close(fd);
    if (n != (ssize_t)(sizeof magic - 1) || memcmp(magic, FIXTURE_MAGIC, sizeof magic - 1) != 0)
        return fail(why, cap, "not a pilot fixture (bad marker)", p->marker);
    if (first) {
        p->root_st = rs;
        p->state_st = ss;
    } else if (rs.st_dev != p->root_st.st_dev || rs.st_ino != p->root_st.st_ino ||
               ss.st_dev != p->state_st.st_dev || ss.st_ino != p->state_st.st_ino) {
        return fail(why, cap, "fixture was replaced after startup", p->root);
    }
    return 0;
}

static int reply_json(ok_response *res, const char *body, size_t len)
{
    return ok_res_bytes(res, 200, "application/json", body, len);
}

/* {"core_error":{"error":CODE[,"exit_code":N],"message":MSG}} with MSG made valid UTF-8. */
static int reply_core_error(ok_response *res, const char *code, int with_exit, int exit_code, const char *msg)
{
    char clean[ERR_DETAIL_MAX + 1], esc[ERR_DETAIL_MAX * 6 + 1], body[sizeof esc + 160];
    size_t n = strlen(msg);
    if (n > ERR_DETAIL_MAX) {
        msg += n - ERR_DETAIL_MAX;
        n = ERR_DETAIL_MAX;
    }
    memcpy(clean, msg, n);
    clean[n] = '\0';
    utf8_sanitize(clean, n);
    if (ok_json_escape(esc, sizeof esc, clean, n) >= sizeof esc) return -1;
    int len = with_exit ? snprintf(body, sizeof body,
                                   "{\"core_error\":{\"error\":\"%s\",\"exit_code\":%d,\"message\":\"%s\"}}",
                                   code, exit_code, esc)
                        : snprintf(body, sizeof body, "{\"core_error\":{\"error\":\"%s\",\"message\":\"%s\"}}",
                                   code, esc);
    if (len < 0 || (size_t)len >= sizeof body) return -1;
    return reply_json(res, body, (size_t)len);
}

static int reply_too_large(ok_response *res)
{
    return reply_core_error(res, "cli_output_too_large", 0, 0, "CLI output exceeded the limit");
}

/* {"<key>":<raw>} where raw is a validated JSON object. */
static int reply_wrapped(ok_response *res, const char *key, const char *raw, size_t raw_len)
{
    size_t klen = strlen(key), len = klen + 4 + raw_len + 1;
    char *body = malloc(len);
    if (!body) return -1;
    body[0] = '{';
    body[1] = '"';
    memcpy(body + 2, key, klen);
    memcpy(body + 2 + klen, "\":", 2);
    memcpy(body + 4 + klen, raw, raw_len);
    body[len - 1] = '}';
    int rc = reply_json(res, body, len);
    free(body);
    return rc;
}

static int is_ws(char c)
{
    return c == ' ' || c == '\t' || c == '\n' || c == '\r';
}

/* Go's WriteHTTPError body: {"error":CODE,"message":MSG}. */
static int reply_http_error(ok_response *res, int status, const char *code, const char *msg)
{
    ok_json_field f[] = { OK_JSON_STR("error", code), OK_JSON_STR("message", msg) };
    return ok_res_json(res, status, f, OK_COUNTOF(f));
}

/* Header value into out: 1 if present once, 0 if absent, -1 if repeated, too long or invalid. */
static int header(const ok_request *req, const char *name, char out[HEADER_MAX])
{
    switch (ok_req_header(req, name, out, HEADER_MAX)) {
    case OK_PARAM_OK: return 1;
    case OK_PARAM_MISSING: return 0;
    default: return -1;
    }
}

/* The Sec-Fetch-Site part of admin.go checkHostOrigin (the OkCore host already refuses a Host other
 * than 127.0.0.1:PORT / localhost:PORT and a foreign Origin, with 403 {"error":"forbidden"}).
 * Absent or empty (as Go's Header.Get), "none" or "same-origin" pass; anything else, including a
 * repeated header, gets 403. Returns 0 to proceed, else the reply is set. */
static int check_fetch_site(const ok_request *req, ok_response *res)
{
    char v[HEADER_MAX];
    int h = header(req, "Sec-Fetch-Site", v);
    if (h == 0 || (h == 1 && (!v[0] || !strcmp(v, "none") || !strcmp(v, "same-origin")))) return 0;
    reply_http_error(res, 403, "cross_site_request", "cross_site_request");
    return -1;
}

/* Fallback handler: the embedded UI ("/" is "/index.html") after the same checks as the API. */
static int serve_asset(const ok_request *req, ok_response *res, void *user)
{
    const char *path = ok_req_path(req);
    (void)user;
    if (check_fetch_site(req, res) != 0) return 0;
    if (strcmp(path, "/") == 0) path = "/index.html";
    for (size_t i = 0; i < OK_EMBEDDED_ASSET_COUNT; i++) {
        const ok_asset *a = &ok_embedded_assets[i];
        if (strcmp(path, a->path) == 0) return ok_res_bytes(res, 200, a->mime, a->data, a->size);
    }
    return reply_http_error(res, 404, "not_found", "not_found");
}

static int api_insights(const ok_request *req, ok_response *res, void *user)
{
    pilot *p = user;
    char why[PILOT_PATH_MAX + 128], detail[RUNCLI_ERR_TAIL + 64], v[HEADER_MAX];
    char *argv[] = { p->cli, "--state", p->state, "insights", NULL };
    runcli_result r;
    int rc;

    if (check_fetch_site(req, res) != 0) return 0;
    if (header(req, ADMIN_HEADER, v) != 1 || strcmp(v, "1") != 0)
        return reply_http_error(res, 403, "admin_header_required",
                                "API requests must send the header '" ADMIN_HEADER ": 1'");
    if (check_fixture(p, 0, why, sizeof why) != 0) return reply_core_error(res, "fixture_invalid", 0, 0, why);
    if (runcli(argv, p->cli_timeout_ms, CLI_STDOUT_MAX, &r) != 0) {
        runcli_free(&r);
        switch (r.status) {
        case RUNCLI_TIMEOUT: return reply_core_error(res, "timeout", 0, 0, "okdiskctl insights timed out");
        case RUNCLI_TOO_LARGE: return reply_too_large(res);
        default:
            snprintf(detail, sizeof detail, "cannot run okdiskctl insights (errno %d)", r.err);
            return reply_core_error(res, "cli_unavailable", 0, 0, detail);
        }
    }

    /* Same decisions as linux/server/cli.go RunWithOptions, with a stricter parse: stdout must be
     * exactly one JSON object, which is then embedded byte for byte. */
    char *s = r.out;
    size_t n = r.out_len;
    while (n && is_ws(*s)) s++, n--;
    while (n && is_ws(s[n - 1])) n--;
    int has_error = 0, valid = jsonv_object(s, n, &has_error) == 0;
    if (valid && has_error) {
        rc = n > CORE_ERROR_MAX ? reply_too_large(res) : reply_wrapped(res, "core_error", s, n);
    } else if (r.exit_code != 0) {
        size_t e = r.err_len;
        const char *t = r.err_tail;
        while (e && is_ws(t[e - 1])) e--;
        while (e && is_ws(*t)) t++, e--;
        memcpy(detail, t, e);
        detail[e] = '\0';
        rc = reply_core_error(res, "cli_failed", 1, r.exit_code, detail);
    } else if (!valid) {
        rc = reply_core_error(res, "cli_bad_output", 0, 0, "CLI did not print a JSON object");
    } else {
        rc = reply_wrapped(res, "core", s, n);
    }
    runcli_free(&r);
    return rc;
}

static int usage(void)
{
    fprintf(stderr, "usage: okdisk-insights --fixture ROOT --cli CLI [--cli-timeout-ms N]\n"
                    "  ROOT  absolute pilot fixture made by pilot/fixture.sh (catalog in ROOT/state)\n"
                    "  CLI   absolute path to okdiskctl\n"
                    "  N     per-request CLI deadline, 1..%d ms (default %d)\n",
            CLI_TIMEOUT_MS_MAX, CLI_TIMEOUT_MS_DEFAULT);
    return 2;
}

static int set_path(char *dst, const char *src)
{
    size_t n = strlen(src);
    if (src[0] != '/' || n + sizeof FIXTURE_MARKER >= PILOT_PATH_MAX) return -1;
    memcpy(dst, src, n + 1);
    return 0;
}

int main(int argc, char **argv)
{
    static const ok_route routes[] = { { "/api/insights", api_insights } };
    static pilot p;
    const char *root = NULL, *cli = NULL, *timeout = NULL;
    char why[PILOT_PATH_MAX + 128];
    struct stat st;
    ok_config cfg;
    ok_app *app;
    int rc;

    umask(077);
    for (int i = 1; i < argc; i++) {
        const char **slot = !strcmp(argv[i], "--fixture") ? &root
                            : !strcmp(argv[i], "--cli")   ? &cli
                            : !strcmp(argv[i], "--cli-timeout-ms") ? &timeout
                                                                   : NULL;
        if (!slot || *slot || i + 1 >= argc) return usage();
        *slot = argv[++i];
    }
    if (!root || !cli) return usage();
    p.cli_timeout_ms = CLI_TIMEOUT_MS_DEFAULT;
    if (timeout) {
        char *end;
        errno = 0;
        unsigned long v = strtoul(timeout, &end, 10);
        if (timeout[0] < '0' || timeout[0] > '9' || *end || errno || v < 1 || v > CLI_TIMEOUT_MS_MAX)
            return usage();
        p.cli_timeout_ms = (unsigned)v;
    }
    if (set_path(p.cli, cli) != 0 || stat(p.cli, &st) != 0 || !S_ISREG(st.st_mode) || access(p.cli, X_OK) != 0) {
        fprintf(stderr, "okdisk-insights: --cli must be an absolute path to an executable file: %s\n", cli);
        return 2;
    }
    if (set_path(p.root, root) != 0 ||
        snprintf(p.state, sizeof p.state, "%s/state", p.root) >= (int)sizeof p.state ||
        snprintf(p.marker, sizeof p.marker, "%s" FIXTURE_MARKER, p.root) >= (int)sizeof p.marker) {
        fprintf(stderr, "okdisk-insights: --fixture must be a short absolute path: %s\n", root);
        return 2;
    }
    if (check_fixture(&p, 1, why, sizeof why) != 0) {
        fprintf(stderr, "okdisk-insights: refusing --fixture: %s\n", why);
        return 2;
    }

    memset(&cfg, 0, sizeof cfg);
    cfg.routes = routes;
    cfg.route_count = OK_COUNTOF(routes);
    cfg.fallback = serve_asset;
    cfg.user = &p;
    cfg.timeout_ms = p.cli_timeout_ms + HOST_TIMEOUT_SLACK_MS;
    cfg.workers = PILOT_WORKERS;
    if (!(app = ok_app_open(&cfg))) {
        fprintf(stderr, "okdisk-insights: cannot listen on 127.0.0.1: %s\n", strerror(errno));
        return 1;
    }
    if (ok_app_stop_on_signals(app) != 0) {
        fprintf(stderr, "okdisk-insights: cannot install signal handlers: %s\n", strerror(errno));
        ok_app_free(app);
        return 1;
    }
    if (printf("http://127.0.0.1:%u/\n", ok_app_port(app)) < 0 || fflush(stdout) != 0) {
        ok_app_free(app);
        return 1;
    }
    rc = ok_app_run(app);
    if (rc != 0) fprintf(stderr, "okdisk-insights: server error: %s\n", strerror(errno));
    ok_app_free(app);
    return rc == 0 ? 0 : 1;
}
