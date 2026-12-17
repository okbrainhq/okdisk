/* net_harness.c - a stand-in daemon for native/compat/net/run.sh: the real net_service on a
 * scratch SERVICE_DIR, with an admin app on 127.0.0.1 that routes /api/listener and /api/share to
 * net_admin_handle (as main.c will), a fake admin UI at "/" (which must never appear on a user or
 * share port) and recording hooks instead of files.c / dav.c.
 *
 *   net_harness --service-dir DIR [--marker FILE]   first stdout line: http://127.0.0.1:PORT/
 *   net_harness --free-port                         print a currently free 127.0.0.1 port
 *   net_harness --caps                              "next=1 peer=1" (OkCore 0.4.1 features)
 *
 * Hooks: user -> {"hook":"user",...}; share -> net_share_guard, net_share_authorize (top = first
 * raw path segment; /slow sleeps 1.5 s first and reports net_req_recheck), then {"hook":"share",...}
 * or the refusal status with an empty body (Go writeReject). writes_possible = FILE exists.
 * Directory names: photos, music (plain), pool (shared); everything else is 404 for the ACL. */
#include "app.h"
#include "net_json.h"
#include "net_service.h"

#include <arpa/inet.h>
#include <netinet/in.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

#define D1 "0123456789abcdef0123456789abcdef"
#define D2 "fedcba9876543210fedcba9876543210"
#define P1 "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

typedef struct harness {
    const char *marker;
    net_service *ns;
    ok_app *admin;
    sigset_t sigs;
} harness;

static const char *lvl(net_access a)
{
    return a == NET_RW ? "rw" : a == NET_RO ? "ro" : "none";
}

static int writes_possible(void *ctx)
{
    harness *h = ctx;
    return h->marker && access(h->marker, F_OK) == 0;
}

static int resolve_top(void *ctx, const char *top, net_top *out)
{
    (void)ctx;
    memset(out, 0, sizeof *out);
    if (!strcmp(top, "photos")) strcpy(out->id, D1);
    else if (!strcmp(top, "music")) strcpy(out->id, D2);
    else if (!strcmp(top, "pool")) out->is_pool = 1, strcpy(out->id, P1);
    else return 404;
    return 0;
}

static int root_ids(void *ctx, char (**ids)[33], size_t *n)
{
    (void)ctx;
    if (!(*ids = calloc(3, 33))) return 500;
    strcpy((*ids)[0], D1);
    strcpy((*ids)[1], D2);
    strcpy((*ids)[2], P1);
    *n = 3;
    return 0;
}

static int user_hook(void *ctx, const net_req *nr, const ok_request *req, ok_response *res)
{
    (void)ctx;
    const char *p = ok_req_path(req);
    int recheck = 0;
    if (!strcmp(p, "/v1/slow")) {
        usleep(1500 * 1000);
        recheck = net_req_recheck(nr);
    }
    app_buf b = {0};
    app_buf_puts(&b, "{\"hook\":\"user\",\"method\":");
    net_json_str(&b, ok_req_method(req), strlen(ok_req_method(req)));
    app_buf_puts(&b, ",\"path\":");
    net_json_str(&b, p, strlen(p));
    app_buf_printf(&b, ",\"writes_ok\":%d,\"max_upload\":%lld,\"access\":\"%s\",\"port\":%u,\"recheck\":%d}", nr->writes_ok,
                   nr->max_upload_bytes, lvl(net_dir_access(nr, D1)), nr->port, recheck);
    int rc = b.failed ? -1 : app_json_n(res, 200, b.p, b.len);
    app_buf_free(&b);
    return rc;
}

static int is_mutation(const char *m)
{
    static const char *const ms[] = {"PUT", "MKCOL", "DELETE", "MOVE", "COPY", "PROPPATCH", "LOCK", "UNLOCK"};
    for (size_t i = 0; i < sizeof ms / sizeof *ms; i++)
        if (!strcmp(m, ms[i])) return 1;
    return 0;
}

static int share_hook(void *ctx, const net_req *nr, const ok_request *req, ok_response *res)
{
    (void)ctx;
    const char *p = ok_req_path(req), *m = ok_req_method(req);
    int st = net_share_guard(nr, req);
    if (st) return ok_res_empty(res, st) ? -1 : 0;
    char top[256] = "";
    const char *seg = p[0] == '/' ? p + 1 : p, *end = strchr(seg, '/');
    size_t l = end ? (size_t)(end - seg) : strlen(seg);
    if (l >= sizeof top) l = sizeof top - 1;
    memcpy(top, seg, l);
    top[l] = 0;
    int slow = !strcmp(top, "slow");
    if (slow) strcpy(top, "photos");
    net_auth a;
    st = net_share_authorize(nr, top, is_mutation(m), &a);
    if (st) return ok_res_empty(res, st) ? -1 : 0;
    int recheck = 0;
    if (slow) {
        usleep(1500 * 1000);
        recheck = net_req_recheck(nr);
    }
    app_buf b = {0};
    app_buf_puts(&b, "{\"hook\":\"share\",\"method\":");
    net_json_str(&b, m, strlen(m));
    app_buf_puts(&b, ",\"top\":");
    net_json_str(&b, top, strlen(top));
    app_buf_printf(&b,
                   ",\"access\":\"%s\",\"root_rw\":%d,\"is_pool\":%d,\"writable\":%d,\"peer\":%d,\"rules\":%zu,\"recheck\":%d,"
                   "\"loopback_only\":%d}",
                   lvl(a.access), a.root_rw, a.has_top && a.top.is_pool, net_share_writable(nr), nr->has_peer,
                   net_req_acl_rules(nr), recheck, nr->loopback_only);
    int rc = b.failed ? -1 : app_json_n(res, 200, b.p, b.len);
    app_buf_free(&b);
    return rc;
}

static int admin_dispatch(const ok_request *req, ok_response *res, void *user)
{
    harness *h = user;
    const char *p = ok_req_path(req), *m = ok_req_method(req);
    if (!strcmp(m, "OPTIONS")) return app_error(res, 405, "method_not_allowed", "OPTIONS is not allowed");
    if (!strcmp(m, "GET") && !strcmp(p, "/")) return ok_res_bytes(res, 200, "text/html; charset=utf-8", "ADMIN-UI", 8);
    if (!strncmp(p, "/api/", 5) && app_require_admin(req, res)) return 0;
    int rc = net_admin_handle(h->ns, req, res);
    if (rc != 1) return rc < 0 ? -1 : 0;
    if (!strcmp(m, "GET") && !strcmp(p, "/api/status")) {
        app_buf b = {0};
        app_buf_puts(&b, "{\"service\":{\"listener\":");
        net_status_json(h->ns, NET_USER, &b);
        app_buf_puts(&b, ",\"notice\":");
        net_notice_json(h->ns, &b);
        app_buf_puts(&b, ",\"share\":");
        net_status_json(h->ns, NET_SHARE, &b);
        app_buf_puts(&b, "}}");
        rc = b.failed ? -1 : app_json_n(res, 200, b.p, b.len);
        app_buf_free(&b);
        return rc;
    }
    return app_error(res, 404, "not_found", "not_found");
}

static void *signal_thread(void *arg)
{
    harness *h = arg;
    int sig;
    sigwait(&h->sigs, &sig);
    net_service_drain(h->ns);
    ok_app_stop(h->admin);
    return NULL;
}

static int free_port(void)
{
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    struct sockaddr_in a = {.sin_family = AF_INET, .sin_port = 0};
    a.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    socklen_t al = sizeof a;
    if (fd < 0 || bind(fd, (struct sockaddr *)&a, sizeof a) != 0 || getsockname(fd, (struct sockaddr *)&a, &al) != 0) return 1;
    printf("%u\n", ntohs(a.sin_port));
    close(fd);
    return 0;
}

int main(int argc, char **argv)
{
    harness h = {0};
    const char *dir = NULL;
    if (argc == 2 && !strcmp(argv[1], "--free-port")) return free_port();
    if (argc == 2 && !strcmp(argv[1], "--caps")) {
        /* OkCore 0.4.1: bind_ipv4 + service_listener and ok_req_peer_ipv4 are always used. */
#if defined(__APPLE__) && defined(OK_HAS_SERVICE_KEEPALIVE) && OK_HAS_SERVICE_KEEPALIVE
        printf("next=1 peer=1 share_keepalive=1\n");
#else
        printf("next=1 peer=1 share_keepalive=0\n");
#endif
        return 0;
    }
    for (int i = 1; i + 1 < argc; i += 2) {
        if (!strcmp(argv[i], "--service-dir")) dir = argv[i + 1];
        else if (!strcmp(argv[i], "--marker")) h.marker = argv[i + 1];
        else return 2;
    }
    if (!dir) return 2;
    signal(SIGPIPE, SIG_IGN);
    sigemptyset(&h.sigs);
    sigaddset(&h.sigs, SIGINT);
    sigaddset(&h.sigs, SIGTERM);
    pthread_sigmask(SIG_BLOCK, &h.sigs, NULL);
    signal(SIGINT, SIG_DFL);
    signal(SIGTERM, SIG_DFL);
    net_hooks hooks = {.ctx = &h, .user_handle = user_hook, .share_handle = share_hook, .writes_possible = writes_possible,
                       .resolve_top = resolve_top, .root_ids = root_ids};
    net_options o = {.service_dir = dir, .workers = 4, .timeout_ms = 10000};
    char why[1024];
    if (net_service_open(&h.ns, &o, &hooks, why, sizeof why) != 0) {
        fprintf(stderr, "net_harness: refusing to start: %s\n", why);
        return 2;
    }
    ok_config cfg;
    memset(&cfg, 0, sizeof cfg);
    cfg.fallback = admin_dispatch;
    cfg.write_handler = admin_dispatch;
    cfg.user = &h;
    cfg.workers = 4;
    cfg.max_upload = 1 << 20;
    if (!(h.admin = ok_app_open(&cfg))) {
        net_service_close(h.ns);
        return 1;
    }
    net_service_start(h.ns, ok_app_port(h.admin));
    pthread_t thr;
    pthread_create(&thr, NULL, signal_thread, &h);
    printf("http://127.0.0.1:%u/\n", ok_app_port(h.admin));
    fflush(stdout);
    int rc = ok_app_run(h.admin);
    pthread_join(thr, NULL);
    net_service_close(h.ns);
    ok_app_free(h.admin);
    return rc ? 1 : 0;
}
