/* okdisk-native: opt-in native OKDisk daemon on OkCore 0.5.0 for one pilot fixture (native/README.md).
 *
 *   okdisk-native --fixture ROOT --cli ABSOLUTE_OKDISKCTL [--port N] [--cli-timeout-ms N]
 *                 [--maint-timeout-ms N] [--shutdown-grace-ms N] [--max-upload BYTES]
 *
 *   okdisk-native --existing --state STATE [--service-dir DIR] [okdiskd's other flags]
 *
 *   okdisk-native --state STATE [--service-dir DIR] [okdiskd's other flags]
 *
 * The second form (opt-in, native/EXISTING.md, existing.c) serves okdiskd's admin site for an
 * existing okdiskd state and service directory instead of a fixture. The third is okdiskd's own
 * command line (what `make run BACKEND=c` and build/selected/okdiskd pass): the same as the second,
 * except that a missing or empty state/service directory gets okdiskd's fresh layout first
 * (existing_init.c). Nothing below changes for the first form, selected by --fixture.
 *
 * ROOT must be a fixture made by pilot/fixture.sh (same checks as build/okdisk-insights). The
 * daemon keeps its own files in ROOT/native (created 0700, locked with flock: one daemon per
 * fixture). Prints http://127.0.0.1:PORT/ as the first stdout line (PORT 0 = ephemeral), then
 * serves the production admin UI (linux/server/static) and the admin API until SIGINT/SIGTERM.
 *
 * Every request: OPTIONS (passed to the write handler by OkCore) goes to the share or is
 * 405 (admin.go/userapi.go), Transfer-Encoding 411, Sec-Fetch-Site other than none/same-origin 403 (admin.go checkHostOrigin; Host and Origin
 * are the host's), then the UI assets (GET), X-OKDisk-Admin: 1 for /api/..., /admin/bin... and
 * /admin/files..., the fixture re-check, /api/okcore/... (OkCore jobs), and the modules: pool,
 * files, dav (when compiled in), admin. Anything else is 404 not_found. */
#include "app.h"
#include "existing.h"
#include "net_service.h"
#ifdef NATIVE_HAVE_DAV
#include "dav_stream.h"
#endif

#include "assets.h"

#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>

#define NATIVE_WORKERS 8
#define CLI_TIMEOUT_MS_DEFAULT 30000
#define CLI_TIMEOUT_MS_MAX 55000 /* + slack stays within OkCore's 60 s timeout_ms */
#define HOST_TIMEOUT_SLACK_MS 5000
#define MAINT_TIMEOUT_MS_MAX 86400000UL
#define GRACE_MS_DEFAULT 10000
#define GRACE_MS_MAX 600000UL
#if defined(NATIVE_HAVE_FILES) || defined(NATIVE_HAVE_DAV)
static size_t default_host_upload(void)
{
    unsigned long long d = 8ULL << 30;
    return (size_t)(d > (unsigned long long)OK_MAX_UPLOAD ? (unsigned long long)OK_MAX_UPLOAD : d);
}
#else
static size_t default_host_upload(void)
{
    return (size_t)1 << 20; /* JSON bodies: the admin API refuses > 64 KiB itself */
}
#endif
#define OKCORE_JOB_WORKERS 2
#define OKCORE_JOB_CAPACITY 64
#define HEADER_MAX 256

static app A;
static existing_cfg X; /* --existing only */
static ok_app *host;
static sigset_t stop_signals; /* SIGINT, SIGTERM; SIGUSR1 ends the signal thread */

static int prefix(const char *s, const char *p)
{
    return strncmp(s, p, strlen(p)) == 0;
}

/* ---- UI assets --------------------------------------------------------------------------------- */

/* GET only (admin.go serves the static files for GET); "/" is the index, "/index.html" is not. */
static int serve_asset(const char *path, ok_response *res)
{
    if (!strcmp(path, "/index.html")) return 1;
    if (!strcmp(path, "/")) path = "/index.html";
    for (size_t i = 0; i < OK_EMBEDDED_ASSET_COUNT; i++) {
        const ok_asset *as = &ok_embedded_assets[i];
        if (!strcmp(path, as->path)) return ok_res_bytes(res, 200, as->mime, as->data, as->size) ? -1 : 0;
    }
    return 1;
}

/* ---- OkCore jobs: /api/okcore/jobs, /api/okcore/jobs/N, /api/okcore/jobs/N/cancel, /api/okcore/events */

static int okcore_job_reply(app *a, ok_response *res, long long id)
{
    char *buf = malloc(OK_MAX_BYTES);
    if (!buf) return -1;
    buf[0] = '\0';
    errno = 0;
    int rc = ok_jobs_json(a->jobs, id, buf, OK_MAX_BYTES);
    int e = errno;
    if (rc < 0) {
        free(buf);
        if (e == ENOENT || e == ESRCH) return app_error(res, 404, "not_found", "operation not found");
        return app_error(res, 500, e == ENOSPC ? "too_large" : "internal_error", strerror(e ? e : EIO));
    }
    rc = app_json_n(res, 200, buf, strnlen(buf, OK_MAX_BYTES));
    free(buf);
    return rc;
}

static int okcore_jobs(app *a, const ok_request *req, ok_response *res)
{
    const char *m = ok_req_method(req), *p = ok_req_path(req) + strlen("/api/okcore/");
    int get = !strcmp(m, "GET");
    if (get && !strcmp(p, "events")) {
        int fd = ok_jobs_subscribe(a->jobs);
        if (fd < 0) return app_error(res, 503, "busy", "cannot subscribe to job events");
        int rc = ok_res_sse(res, fd);
        close(fd); /* ok_res_sse keeps its own duplicate */
        return rc;
    }
    if (get && !strcmp(p, "jobs")) return okcore_job_reply(a, res, 0);
    if (!prefix(p, "jobs/")) return app_error(res, 404, "not_found", "not_found");
    p += 5;
    char *end;
    errno = 0;
    long long id = (*p >= '1' && *p <= '9') ? strtoll(p, &end, 10) : 0;
    if (id <= 0 || errno) return app_error(res, 404, "not_found", "not_found");
    if (get && !*end) return okcore_job_reply(a, res, id);
    if (!strcmp(m, "POST") && !strcmp(end, "/cancel")) {
        errno = 0;
        if (ok_jobs_cancel(a->jobs, id) != 0) {
            int e = errno;
            if (e == ENOENT || e == ESRCH) return app_error(res, 404, "not_found", "operation not found");
            return app_error(res, 409, "conflict", "operation is not running");
        }
        return okcore_job_reply(a, res, id);
    }
    return app_error(res, 404, "not_found", "not_found");
}

/* ---- dispatch ---------------------------------------------------------------------------------- */

#define TRY(call)                                                                                  \
    do {                                                                                           \
        int rc_ = (call);                                                                          \
        if (rc_ != 1) return rc_ < 0 ? -1 : 0;                                                     \
    } while (0)

static int dispatch(const ok_request *req, ok_response *res, void *user)
{
    app *a = user;
    const char *m = ok_req_method(req), *p = ok_req_path(req);
    char v[HEADER_MAX], why[PATH_MAX + 160];

    if (!strcmp(m, "OPTIONS")) { /* OkCore 0.3 final passes it to the write handler */
        if (a->existing) return app_error(res, 405, "method_not_allowed", "OPTIONS is not allowed");
#ifdef NATIVE_HAVE_DAV
        /* the share answers it (DAV, Allow) under its own guards */
        if (app_check_fixture(a, 0, why, sizeof why) != 0) return app_error(res, 503, "fixture_invalid", why);
        TRY(dav_handle(a, req, res));
#endif
        /* admin.go / userapi.go: OPTIONS is 405 before any other check */
        return app_error(res, 405, "method_not_allowed", "OPTIONS is not allowed");
    }
    /* The share (/dav, /_okdisk/ here) applies Go's own framing (dav.go: chunked PUT and XML
     * bodies accepted, other uses 400/501); okdiskd's admin and user API refuse any (411). */
    int share_path = !a->existing && ((prefix(p, "/dav") && (!p[4] || p[4] == '/')) || prefix(p, "/_okdisk/"));
    if (!share_path && ok_req_header(req, "Transfer-Encoding", v, sizeof v) != OK_PARAM_MISSING)
        return app_error(res, 411, "length_required", "Transfer-Encoding is not accepted; send Content-Length");
    int h = ok_req_header(req, "Sec-Fetch-Site", v, sizeof v);
    if (h != OK_PARAM_MISSING && !(h == OK_PARAM_OK && (!v[0] || !strcmp(v, "none") || !strcmp(v, "same-origin"))))
        return app_error(res, 403, "cross_site_request", "cross_site_request");
    if (!strcmp(m, "GET")) TRY(serve_asset(p, res));
    int admin_route = prefix(p, "/api/") || !strcmp(p, "/admin/bin") || prefix(p, "/admin/bin/") ||
                      !strcmp(p, "/admin/files") || prefix(p, "/admin/files/");
#ifdef NATIVE_HAVE_FILES
    if (admin_route && !files_admin_download(req) && app_require_admin(req, res)) return 0;
#else
    if (admin_route && app_require_admin(req, res)) return 0;
#endif
    /* Existing mode serves okdiskd's admin site only: /v1 (user listener), /dav and /_okdisk
     * (share) are other listeners there (EXISTING.md); 404 as admin.go. */
    if (a->existing && !admin_route) return app_error(res, 404, "not_found", "not_found");
    if (app_check_fixture(a, 0, why, sizeof why) != 0)
        return app_error(res, 503, a->existing ? "layout_invalid" : "fixture_invalid", why);
    if (prefix(p, "/api/okcore/")) return okcore_jobs(a, req, res) ? -1 : 0;
    /* GET/PUT /api/listener and /api/share (net_service: okdiskd's admin.go routes) */
    if (a->net) TRY(net_admin_handle(a->net, req, res));
#ifdef NATIVE_HAVE_POOL
    if (!a->existing || a->xcfg->pools_served) TRY(pool_handle(a, req, res));
#endif
#ifdef NATIVE_HAVE_FILES
    TRY(files_handle(a, req, res));
#endif
#ifdef NATIVE_HAVE_DAV
    if (!a->existing) TRY(dav_handle(a, req, res));
#endif
    TRY(admin_handle(a, req, res));
    return app_error(res, 404, "not_found", "not_found");
}

/* ---- startup ----------------------------------------------------------------------------------- */

static int usage(void)
{
    fprintf(stderr,
            "usage: okdisk-native --fixture ROOT --cli CLI [--port N] [--cli-timeout-ms N]\n"
            "                     [--maint-timeout-ms N] [--shutdown-grace-ms N] [--max-upload BYTES]\n"
            "       okdisk-native [--existing] --state STATE [okdiskd flags]   (okdisk-native -h: details)\n"
            "  ROOT  absolute pilot fixture made by pilot/fixture.sh (catalog in ROOT/state)\n"
            "  CLI   absolute path to okdiskctl\n"
            "  --port               loopback port, 0..65535 (default 0: ephemeral)\n"
            "  --cli-timeout-ms     deadline of CLI calls made while answering, 1..%d (default %d)\n"
            "  --maint-timeout-ms   deadline of maintenance jobs, 0..%lu (default 0: none)\n"
            "  --shutdown-grace-ms  wait for a running job at shutdown before cancelling it,\n"
            "                       0..%lu (default %d)\n"
            "  --max-upload         largest request body the host accepts (default %zu)\n",
            CLI_TIMEOUT_MS_MAX, CLI_TIMEOUT_MS_DEFAULT, MAINT_TIMEOUT_MS_MAX, GRACE_MS_MAX, GRACE_MS_DEFAULT,
            default_host_upload());
    return 2;
}

static int number(const char *s, unsigned long long lo, unsigned long long hi, unsigned long long *out)
{
    char *end;
    if (!s || s[0] < '0' || s[0] > '9') return -1;
    errno = 0;
    unsigned long long v = strtoull(s, &end, 10);
    if (*end || errno || v < lo || v > hi) return -1;
    *out = v;
    return 0;
}

static int refuse(const char *what, const char *detail)
{
    fprintf(stderr, "okdisk-native: %s%s%s\n", what, detail ? ": " : "", detail ? detail : "");
    return 2;
}

/* ROOT/native/NAME (or ROOT/native itself when name is NULL): a private directory, created 0700. */
static int private_subdir(const char *path)
{
    struct stat st;
    if (mkdir(path, 0700) != 0 && errno != EEXIST) return -1;
    if (lstat(path, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != geteuid() ||
        (st.st_mode & (S_IWGRP | S_IWOTH))) {
        errno = ENOTDIR;
        return -1;
    }
    return 0;
}

/* dir/name into one of the static path buffers (startup only); NULL if too long. */
static char *join(const char *dir, const char *name)
{
    static char paths[12][PATH_MAX];
    static int used;
    size_t d = strlen(dir), n = strlen(name);
    if (used == 12 || d + n + 2 > PATH_MAX) return NULL;
    char *s = paths[used++];
    memcpy(s, dir, d);
    s[d] = '/';
    memcpy(s + d + 1, name, n + 1);
    return s;
}

/* At exit: rmdir RUN's subdirectories and RUN itself, only when empty (removing our own
 * EXISTING_RUN_MARKER only when nothing else remains in RUN). Staged files left by a failure
 * stay with their marker so inspection works and the next start under service.lock can clean them. */
static void remove_run_tmp(const char *run)
{
    static const char *const sub[] = { "files/uploads", "files/downloads", "files", "dav", "pool" };
    char p[PATH_MAX];
    if (!run) return;
    for (size_t i = 0; i < sizeof sub / sizeof sub[0]; i++)
        if (snprintf(p, sizeof p, "%s/%s", run, sub[i]) < (int)sizeof p) (void)rmdir(p);
    int rfd = open(run, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (rfd >= 0) {
        struct stat rst;
        int dupfd = fstat(rfd, &rst) == 0 && S_ISDIR(rst.st_mode) && rst.st_uid == geteuid() ? dup(rfd) : -1;
        DIR *d = dupfd >= 0 ? fdopendir(dupfd) : NULL;
        if (d) {
            int saw_marker = 0, other = 0;
            struct dirent *e;
            while ((e = readdir(d))) {
                if (!strcmp(e->d_name, ".") || !strcmp(e->d_name, "..")) continue;
                if (!strcmp(e->d_name, EXISTING_RUN_MARKER)) saw_marker = 1;
                else {
                    other = 1;
                    break;
                }
            }
            closedir(d);
            if (saw_marker && !other) {
                struct stat mst;
                char buf[64];
                size_t want = sizeof EXISTING_RUN_MARKER_LINE - 1;
                int mfd = openat(rfd, EXISTING_RUN_MARKER, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC | O_NOCTTY);
                if (mfd >= 0) {
                    int ok = fstat(mfd, &mst) == 0 && S_ISREG(mst.st_mode) && mst.st_uid == geteuid() &&
                             mst.st_dev == rst.st_dev && mst.st_nlink == 1 && (size_t)mst.st_size == want &&
                             pread(mfd, buf, sizeof buf, 0) == (ssize_t)want &&
                             !memcmp(buf, EXISTING_RUN_MARKER_LINE, want);
                    close(mfd);
                    if (ok) (void)unlinkat(rfd, EXISTING_RUN_MARKER, 0);
                }
            }
        } else if (dupfd >= 0) {
            close(dupfd);
        }
        close(rfd);
    }
    (void)rmdir(run);
}

static void *signal_thread(void *arg)
{
    int sig;
    (void)arg;
    for (;;) {
        if (sigwait(&stop_signals, &sig) != 0) continue;
        if (sig == SIGUSR1) return NULL;
        fprintf(stderr, "okdisk-native: signal %d: stopping\n", sig);
        admin_stop(&A);
        if (A.net) net_service_drain(A.net); /* listeners answer 503 shutting_down from now on */
        ok_app_stop(host);
    }
}

/* Everything after the mode's own checks and locks: the admin module, OkCore jobs, the pool
 * module, the host; serves until a stop signal. The exit status (README "Exit status"). */
static int serve(unsigned port, size_t upload, unsigned grace)
{
    pthread_t sig_thr;
    ok_config cfg;
    int rc;
    if (admin_init(&A) != 0) {
        remove_run_tmp(A.run_tmp);
        return refuse("cannot initialise the admin module", NULL);
    }
    if (!(A.jobs = ok_jobs_new(OKCORE_JOB_WORKERS, OKCORE_JOB_CAPACITY))) {
        remove_run_tmp(A.run_tmp);
        return refuse("cannot create the OkCore job runner", strerror(errno));
    }
#ifdef NATIVE_HAVE_POOL
    /* Before anything is served (pool_api.h): settle an interrupted drain, converge whole-pool
     * operations, replay pending steps and resume drains on A.jobs. On failure pools are refused
     * (every pool route answers 500) and their members stay hidden; the rest is served. An
     * existing okdiskd directory whose pools cannot be served is refused instead (EXISTING.md). */
    if ((!A.existing || A.xcfg->pools_served) && pool_recover(&A) != 0) {
        if (A.existing) {
            ok_jobs_free(A.jobs);
            remove_run_tmp(A.run_tmp);
            return refuse("refusing --existing: the shared directories of this service directory cannot be served (see above)",
                          NULL);
        }
        fprintf(stderr, "okdisk-native: shared directories are not served (see above)\n");
    }
#endif

    /* The user API listener and the share of service.json (LISTENERS.md), before the admin app
     * as okdiskd: an unreadable service.json refuses the start; nothing is bound yet. */
    if (A.service) {
        char why[PATH_MAX + 512];
        if (net_wire_open(&A, A.cli_timeout_ms + HOST_TIMEOUT_SLACK_MS, why, sizeof why) != 0) {
            ok_jobs_free(A.jobs);
            remove_run_tmp(A.run_tmp);
            return refuse("refusing the service directory's listener settings", why);
        }
    }

    memset(&cfg, 0, sizeof cfg);
    cfg.port = port;
    /* admin.go AdminCSP on every reply of the admin site (also host errors), with COOP and Date */
    cfg.html_isolation = OK_HTML_POLICY_FORM;
    cfg.fallback = dispatch;
    cfg.write_handler = dispatch;
    cfg.max_upload = upload;
    cfg.user = &A;
    cfg.timeout_ms = A.cli_timeout_ms + HOST_TIMEOUT_SLACK_MS;
    cfg.workers = NATIVE_WORKERS;
    if (!(host = ok_app_open(&cfg))) {
        fprintf(stderr, "okdisk-native: cannot listen on 127.0.0.1:%u: %s\n", port, strerror(errno));
        if (A.net) net_service_close(A.net), A.net = NULL;
        if (!A.existing) return 1;
        remove_run_tmp(A.run_tmp);
        return 2; /* okdiskd: "cannot bind admin site", exit 2 */
    }
    A.port = ok_app_port(host);
    if (pthread_create(&sig_thr, NULL, signal_thread, NULL) != 0) {
        fprintf(stderr, "okdisk-native: cannot start the signal thread\n");
        if (A.net) net_service_close(A.net), A.net = NULL;
        ok_app_free(host);
        return 1;
    }
    /* Go StartFromConfig after the admin port is known; a failure is the listener's error. */
    if (A.net) net_service_start(A.net, A.port);
    /* Fixture: the URL alone; existing: okdiskd's line ("okdiskd: admin site URL") with this
     * daemon's name. Either way the first stdout line, flushed. */
    int printed = (A.existing ? printf("okdisk-native: admin site http://127.0.0.1:%u/\n", A.port)
                              : printf("http://127.0.0.1:%u/\n", A.port)) >= 0 &&
                  fflush(stdout) == 0;
    if (!printed) ok_app_stop(host); /* nobody can learn the URL: stop at once */
    else if (A.existing)
        fprintf(stderr, "okdisk-native: serving the admin site of state %s, service directory %s%s on http://127.0.0.1:%u/ "
                        "(loopback only; shared directories %s)\n",
                A.state, A.service, A.xcfg->created ? " (new okdiskd layout)" : "", A.port,
                A.xcfg->pools_served ? "served" : "not served (none present)");
    else fprintf(stderr, "okdisk-native: serving fixture %s on http://127.0.0.1:%u/ (loopback only)\n", A.root, A.port);
    rc = ok_app_run(host);
    if (rc != 0) fprintf(stderr, "okdisk-native: server error: %s\n", strerror(errno));
    int forced = admin_shutdown(&A, grace);
    /* listener handlers may still use A.jobs and A.data_mu: closed (and joined) first */
    if (A.net) net_service_close(A.net), A.net = NULL;
#ifdef NATIVE_HAVE_DAV
    dav_stream_shutdown();
#endif
    ok_jobs_free(A.jobs);
    pthread_kill(sig_thr, SIGUSR1);
    pthread_join(sig_thr, NULL);
    ok_app_free(host);
    remove_run_tmp(A.run_tmp);
    return rc != 0 || forced || !printed ? 1 : 0;
}

/* --fixture ROOT (README). */
static int main_fixture(int argc, char **argv)
{
    const char *root = NULL, *cli = NULL, *port_s = NULL, *cto_s = NULL, *mto_s = NULL, *grace_s = NULL,
               *upload_s = NULL;
    unsigned long long port = 0, cto = CLI_TIMEOUT_MS_DEFAULT, mto = 0, grace = GRACE_MS_DEFAULT,
                       upload = default_host_upload();
    char why[PATH_MAX + 160];
    struct stat st;
    int rc;

    for (int i = 1; i < argc; i++) {
        const char **slot = !strcmp(argv[i], "--fixture")            ? &root
                            : !strcmp(argv[i], "--cli")              ? &cli
                            : !strcmp(argv[i], "--port")             ? &port_s
                            : !strcmp(argv[i], "--cli-timeout-ms")   ? &cto_s
                            : !strcmp(argv[i], "--maint-timeout-ms") ? &mto_s
                            : !strcmp(argv[i], "--shutdown-grace-ms") ? &grace_s
                            : !strcmp(argv[i], "--max-upload")       ? &upload_s
                                                                     : NULL;
        if (!slot || *slot || i + 1 >= argc) return usage();
        *slot = argv[++i];
    }
    if (!root || !cli) return usage();
    if ((port_s && number(port_s, 0, 65535, &port)) || (cto_s && number(cto_s, 1, CLI_TIMEOUT_MS_MAX, &cto)) ||
        (mto_s && number(mto_s, 0, MAINT_TIMEOUT_MS_MAX, &mto)) ||
        (grace_s && number(grace_s, 0, GRACE_MS_MAX, &grace)) ||
        (upload_s && number(upload_s, 1, OK_MAX_UPLOAD, &upload)))
        return usage();

    if (cli[0] != '/' || strlen(cli) >= PATH_MAX || stat(cli, &st) != 0 || !S_ISREG(st.st_mode) ||
        access(cli, X_OK) != 0)
        return refuse("--cli must be an absolute path to an executable file", cli);
    if (root[0] != '/' || strlen(root) + 64 >= PATH_MAX)
        return refuse("--fixture must be a short absolute path", root);

    A.root = root;
    A.cli = cli;
    A.state = join(root, "state");
    A.stores = join(root, "stores");
    pthread_mutex_init(&A.mu, NULL);
    pthread_mutex_init(&A.data_mu, NULL);
    A.cli_timeout_ms = (unsigned)cto;
    A.maint_timeout_ms = (unsigned)mto;
    A.host_max_upload = (size_t)upload;
    A.explicit_max_upload = upload_s != NULL;
    A.share_max_bytes = (long long)upload;
    if (upload_s && upload > (unsigned long long)app_max_temp_bytes(&A)) A.max_temp_bytes = (long long)upload;
    if (!A.state || !A.stores) return refuse("out of memory", NULL);
    /* The fixture first (nothing is created in a directory that is not one), then ROOT/native. */
    if (app_check_fixture(&A, 1, why, sizeof why) != 0) return refuse("refusing --fixture", why);
    if (!app_canonical_dir(A.stores)) return refuse("refusing --fixture: no stores directory", A.stores);
    char *work = join(root, "native");
    if (!work || private_subdir(work) != 0)
        return refuse("refusing --fixture: cannot use the daemon directory", work ? work : root);
    A.work = work;
    if (app_check_fixture(&A, 1, why, sizeof why) != 0) return refuse("refusing --fixture", why);

    /* One daemon per fixture (okdiskd: service.lock). Held until exit. */
    char *lock = join(work, "daemon.lock");
    int lock_fd = lock ? open(lock, O_RDWR | O_CREAT | O_NOFOLLOW | O_CLOEXEC, 0600) : -1;
    if (lock_fd < 0) return refuse("cannot open the daemon lock", lock ? lock : work);
    if (flock(lock_fd, LOCK_EX | LOCK_NB) != 0)
        return refuse(errno == EWOULDBLOCK ? "another okdisk-native is already serving this fixture"
                                           : "cannot lock the fixture",
                      root);
#ifdef NATIVE_HAVE_POOL
    /* The pool module keeps pools.json and pool-ops.json in ROOT/service, the files okdiskd keeps
     * in its --service-dir: hold okdiskd's own lock there too (service/service.lock, flock), so
     * an okdiskd on ROOT/service and this daemon can never write them at the same time. */
    char *svc = join(root, "service");
    if (!svc || private_subdir(svc) != 0) return refuse("refusing --fixture: cannot use the service directory", svc ? svc : root);
    A.service = svc;
    char *svc_lock = join(svc, "service.lock");
    int svc_lock_fd = svc_lock ? open(svc_lock, O_RDWR | O_CREAT | O_NOFOLLOW | O_CLOEXEC, 0600) : -1;
    if (svc_lock_fd < 0) return refuse("cannot open the service lock", svc_lock ? svc_lock : svc);
    if (flock(svc_lock_fd, LOCK_EX | LOCK_NB) != 0)
        return refuse(errno == EWOULDBLOCK ? "another okdiskd or okdisk-native is using the service directory"
                                           : "cannot lock the service directory",
                      svc);
#endif
    app_cli_res cr;
    int confined = app_catalog_check(&A, &cr, why, sizeof why);
    app_cli_free(&cr);
    if (confined != 0) return refuse("refusing --fixture", why);
    A.candidates = join(work, "candidates");
    A.tmp = join(work, "tmp");
    if (!A.candidates || !A.tmp || private_subdir(A.candidates) != 0 || private_subdir(A.tmp) != 0)
        return refuse("cannot create the daemon directories in", work);
    /* This run's own staging directory: new and empty by construction (mkdtemp), so the modules
     * never stage next to, replace or remove a file that predates this process. */
    char *run_tmp = join(A.tmp, "run.XXXXXX");
    if (!run_tmp || !mkdtemp(run_tmp)) return refuse("cannot create a staging directory in", A.tmp);
    A.run_tmp = run_tmp;
    rc = serve((unsigned)port, (size_t)upload, (unsigned)grace);
#ifdef NATIVE_HAVE_POOL
    close(svc_lock_fd);
#endif
    close(lock_fd);
    return rc;
}

/* --existing (existing.h): okdiskd's flags, its state and service directory, its lock. compat:
 * okdiskd's flags alone (existing_init.c): the same, after making okdiskd's fresh layout when the
 * service directory is missing, empty or half made, and creating a missing state directory. */
static int main_existing(int argc, char **argv, int compat)
{
    char why[PATH_MAX + 512];
    const char *what = compat ? "refusing to start" : "refusing --existing";
    int lock_fd = -1, rc = compat ? existing_parse_compat(argc, argv, &X) : existing_parse(argc, argv, &X);
    if (rc) return rc == 1 ? 0 : 2;
    double cto = X.cli_timeout_s * 1000.0;
    A.cli_timeout_ms = cto >= CLI_TIMEOUT_MS_MAX ? CLI_TIMEOUT_MS_MAX : cto < 1 ? 1 : (unsigned)cto;
    A.maint_timeout_ms = (unsigned)(X.maint_timeout_s * 1000.0);
    if (X.maint_timeout_s > 0 && !A.maint_timeout_ms) A.maint_timeout_ms = 1;
    pthread_mutex_init(&A.mu, NULL);
    pthread_mutex_init(&A.data_mu, NULL);
    if (compat && existing_init(&A, &X, &lock_fd, why, sizeof why) != 0) return refuse(what, why);
    if (existing_open(&A, &X, &lock_fd, why, sizeof why) != 0) return refuse(what, why);
    if ((compat && existing_init_state(&A, &X, why, sizeof why) != 0) || existing_prepare(&A, lock_fd, why, sizeof why) != 0) {
        close(lock_fd);
        return refuse(what, why);
    }
    A.max_transfers = X.max_transfers;
    A.max_temp_bytes = X.max_temp_bytes;
    A.disk_reserve = X.disk_reserve < 0 ? 0 : X.disk_reserve;
    A.has_disk_reserve = 1;
    unsigned long long hlim = (unsigned long long)X.max_temp_bytes;
    unsigned long long hcap = (unsigned long long)OK_MAX_UPLOAD;
    if (hlim > hcap) hlim = hcap;
    A.share_max_bytes = (long long)(hlim ? hlim : 1);
    if (hlim < (64ULL << 10) && (64ULL << 10) <= hcap) hlim = 64ULL << 10;
    A.host_max_upload = (size_t)hlim;
    rc = serve((unsigned)X.admin_port, A.host_max_upload, (unsigned)(X.shutdown_grace_s * 1000.0));
    close(lock_fd);
    return rc;
}

int main(int argc, char **argv)
{
    umask(077);
    /* Signals go to one thread (blocked everywhere else): blocked before any thread exists
     * (ok_jobs_new's workers, OkCore's workers), so a stop signal can never be delivered to a
     * thread that does not block it (where an inherited SIG_IGN, as for background jobs of a
     * non-interactive shell, would discard it). The CLI children get an empty mask and default
     * dispositions before execve. */
    signal(SIGPIPE, SIG_IGN);
    sigemptyset(&stop_signals);
    sigaddset(&stop_signals, SIGINT);
    sigaddset(&stop_signals, SIGTERM);
    sigaddset(&stop_signals, SIGUSR1);
    pthread_sigmask(SIG_BLOCK, &stop_signals, NULL);
    /* Reset after blocking: a background job of a non-interactive shell inherits SIGINT as
     * SIG_IGN, and on macOS/POSIX a blocked SIG_IGN signal is discarded before sigwait sees it. */
    signal(SIGINT, SIG_DFL);
    signal(SIGTERM, SIG_DFL);
    signal(SIGUSR1, SIG_DFL);
    if (existing_requested(argc, argv)) return main_existing(argc, argv, 0);
    /* okdiskd's command line alone (no --fixture anywhere): build/selected/okdiskd, make run */
    if (existing_compat_requested(argc, argv)) return main_existing(argc, argv, 1);
    return main_fixture(argc, argv);
}
