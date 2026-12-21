/* third_party/okcore/tests/http_host.c - host smoke test for the OkCore 0.6.0 embeddable HTTP
 * API (include/ok/http.h). Built twice by test_bundle.sh: once linked against the bundled
 * lib/libokcore.a (with ok/ok.h and ok/front.h, to prove the headers coexist and OK_HTTP_VERSION
 * equals OK_VERSION) and once against src/ok_web.c + src/ok_http_head.h alone (the vendorable
 * sans-I/O files).
 *
 *   http_host WEBROOT      WEBROOT holds index.html ("<h1>hi</h1>\n") and app.js; exit 0 = pass
 */
#include <ok/http.h>
#ifdef HTTP_HOST_WITH_OK_H
#include <ok/front.h>
#include <ok/ok.h>
#endif

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#ifdef HTTP_HOST_WITH_OK_H
_Static_assert(OK_VERSION_MAJOR == 0 && OK_VERSION_MINOR == 6 && OK_VERSION_PATCH == 0,
               "bundled ok/ok.h is not OkCore 0.6.0");
_Static_assert(OK_FRONT_API == 1, "bundled ok/front.h has unexpected OK_FRONT_API");
#endif

static int fails;
#define CHECK(cond, ...) do { if (!(cond)) { fails++; fprintf(stderr, "FAIL %s:%d: ", __FILE__, __LINE__); \
    fprintf(stderr, __VA_ARGS__); fputc('\n', stderr); } } while (0)

/* Output queue for one connection. */
typedef struct { char buf[65536]; size_t len; int fail_writes; } conn;

static int conn_write(void *ctx, const void *data, size_t len)
{
    conn *c = ctx;
    if (c->fail_writes || c->len + len > sizeof c->buf) return -1;
    memcpy(c->buf + c->len, data, len);
    c->len += len;
    return 0;
}

static void conn_reset(conn *c, ok_http_out *out)
{
    c->len = 0; c->fail_writes = 0; c->buf[0] = '\0';
    *out = (ok_http_out){ conn_write, c, 0, 0 };
}

static const char *body_of(conn *c)
{
    c->buf[c->len < sizeof c->buf ? c->len : sizeof c->buf - 1] = '\0';
    const char *b = strstr(c->buf, "\r\n\r\n");
    return b ? b + 4 : "";
}

static int status_of(const conn *c)
{
    int st = 0;
    return sscanf(c->buf, "HTTP/1.1 %d ", &st) == 1 ? st : -1;
}

static int has_line(const conn *c, const char *line)
{
    char want[256];
    snprintf(want, sizeof want, "\r\n%s\r\n", line);
    return strstr(c->buf, want) != NULL;
}

/* Handlers. */
static int h_hello(ok_http_out *out, const ok_http_request *req, void *user)
{
    (void)user;
    ok_http_str q = req->query;
    char body[128];
    int n = snprintf(body, sizeof body, "hello %.*s\n", (int)q.len, q.s);
    const ok_http_field f[] = { { "X-Test", "1" } };
    return ok_http_respond(out, 200, "text/plain; charset=utf-8", body, (size_t)n, f, 1) == 0
               ? OK_HTTP_DONE : OK_HTTP_FAILED;
}

static int h_api(ok_http_out *out, const ok_http_request *req, void *user)
{
    (void)out; (void)user;
    if (ok_http_eq(req->path, "/api/next")) return OK_HTTP_NEXT;   /* falls through to static/404 */
    if (ok_http_eq(req->path, "/api/teapot")) return 418;
    if (ok_http_eq(req->path, "/api/later")) return OK_HTTP_DEFERRED;
    if (ok_http_eq(req->path, "/api/silent")) return OK_HTTP_DONE;  /* wrote nothing: 500 */
    return ok_http_respond(out, 200, "application/json", "{}", 2, NULL, 0) == 0 ? OK_HTTP_DONE
                                                                                : OK_HTTP_FAILED;
}

static int h_ws(ok_http_out *out, const ok_http_request *req, void *user)
{
    (void)user;
    ok_http_str key;
    int st = ok_http_ws_check(req, &key);
    if (st) return ok_http_ws_refuse(out, st) == 0 ? OK_HTTP_DONE : OK_HTTP_FAILED;
    /* RFC 6455 sample key -> accept value. */
    if (!ok_http_eq(key, "dGhlIHNhbXBsZSBub25jZQ==")) return 400;
    return ok_http_ws_respond(out, "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=") == 0 ? OK_HTTP_UPGRADED
                                                                         : OK_HTTP_FAILED;
}

static int admit(const ok_http_request *req, void *user)
{
    (void)user;
    ok_http_str host;
    if (ok_http_header(req, "Host", &host) != 1) return 400;
    return ok_http_eq_nocase(host, "127.0.0.1:8080") ? 0 : 403;
}

static int file_cb(ok_http_out *out, const ok_http_request *req, const char *file,
                   const char *type, void *user)
{
    (void)req; (void)user;
    FILE *f = fopen(file, "rb");
    if (!f) return 404;
    char data[4096];
    size_t n = fread(data, 1, sizeof data, f);
    fclose(f);
    if (ok_http_respond_head(out, 200, type, n, NULL, 0) != 0) return OK_HTTP_FAILED;
    return out->write(out->ctx, data, n) == 0 ? OK_HTTP_DONE : OK_HTTP_FAILED;
}

static const ok_http_route routes[] = {
    { "/hello", 0, h_hello, NULL },
    { "/api/", OK_HTTP_PREFIX, h_api, NULL },
    { "/ws", 0, h_ws, NULL },
    { "/_ok/", OK_HTTP_PREFIX, NULL, NULL },   /* reserved namespace -> 404 */
};

static uint64_t last_bytes;

static int serve(const ok_http_site *site, conn *c, const char *req, size_t *head_len)
{
    ok_http_out out;
    conn_reset(c, &out);
    int rc = ok_http_serve(site, NULL, &out, req, strlen(req), head_len);
    /* out.bytes counts ok_http_* writes only; file_cb streams the body with raw write(). */
    CHECK(out.bytes <= c->len, "out.bytes %llu > written %zu", (unsigned long long)out.bytes, c->len);
    last_bytes = out.bytes;
    return rc;
}

#define H "Host: 127.0.0.1:8080\r\n"

int main(int argc, char **argv)
{
    if (argc != 2) { fprintf(stderr, "usage: http_host WEBROOT\n"); return 2; }
    static conn c;
    ok_http_site site = { routes, sizeof routes / sizeof routes[0], admit, argv[1], NULL, NULL, 0,
                          file_cb, NULL };
    size_t head_len = 0;
    int rc;

#ifdef HTTP_HOST_WITH_OK_H
    CHECK(strcmp(OK_HTTP_VERSION, OK_VERSION) == 0, "OK_HTTP_VERSION %s != OK_VERSION %s",
          OK_HTTP_VERSION, OK_VERSION);
#endif
    CHECK(strcmp(OK_HTTP_VERSION, "0.6.0") == 0, "OK_HTTP_VERSION is %s", OK_HTTP_VERSION);

    /* Exact route, query, extra field and the fixed security headers. */
    rc = serve(&site, &c, "GET /hello?world HTTP/1.1\r\n" H "\r\n", &head_len);
    CHECK(rc == OK_HTTP_DONE && status_of(&c) == 200, "route: rc=%d status=%d", rc, status_of(&c));
    CHECK(strcmp(body_of(&c), "hello world\n") == 0, "route body: %s", body_of(&c));
    CHECK(has_line(&c, "X-Test: 1") && has_line(&c, "Content-Length: 12") &&
          has_line(&c, "Connection: close") && has_line(&c, "X-Content-Type-Options: nosniff") &&
          has_line(&c, "X-Frame-Options: DENY") && has_line(&c, "Cross-Origin-Resource-Policy: same-origin") &&
          has_line(&c, "Cache-Control: no-cache"), "route head: %s", c.buf);
    CHECK(head_len == strlen("GET /hello?world HTTP/1.1\r\n" H "\r\n"), "head_len %zu", head_len);
    CHECK(last_bytes == c.len, "route: out.bytes %llu != written %zu", (unsigned long long)last_bytes, c.len);

    /* Static files: "/" -> index.html, content types by extension, traversal refused. */
    rc = serve(&site, &c, "GET / HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(rc == OK_HTTP_DONE && status_of(&c) == 200 && strcmp(body_of(&c), "<h1>hi</h1>\n") == 0 &&
          has_line(&c, "Content-Type: text/html; charset=utf-8"), "index: %s", c.buf);
    rc = serve(&site, &c, "GET /app.js HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 200 && strstr(c.buf, "Content-Type: text/javascript") != NULL, "app.js: %s", c.buf);
    serve(&site, &c, "GET /../etc/passwd HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 404, "traversal: %d", status_of(&c));
    serve(&site, &c, "GET /.hidden HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 404, "dotfile: %d", status_of(&c));
    serve(&site, &c, "GET /missing.txt HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 404 && strcmp(body_of(&c), "404 Not Found\n") == 0, "missing: %s", c.buf);

    /* Prefix routes: handler statuses, NEXT, DEFERRED, rule violations; reserved namespace. */
    serve(&site, &c, "GET /api/x HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 200 && strcmp(body_of(&c), "{}") == 0, "api: %s", c.buf);
    serve(&site, &c, "GET /api/teapot HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 418, "teapot: %d", status_of(&c));
    serve(&site, &c, "GET /api/next HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 404, "next: %d", status_of(&c));
    rc = serve(&site, &c, "GET /api/later HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(rc == OK_HTTP_DEFERRED && c.len == 0, "deferred: rc=%d len=%zu", rc, c.len);
    serve(&site, &c, "GET /api/silent HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 500, "silent: %d", status_of(&c));
    serve(&site, &c, "GET /_ok/anything HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 404, "reserved: %d", status_of(&c));

    /* Request rules in order: parse, admit, method, body. */
    serve(&site, &c, "GET / HTTP/1.1\r\nHost: evil.example\r\n\r\n", NULL);
    CHECK(status_of(&c) == 403, "admit: %d", status_of(&c));
    serve(&site, &c, "POST /hello HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 405 && has_line(&c, "Allow: GET"), "405: %s", c.buf);
    serve(&site, &c, "HEAD /hello HTTP/1.1\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 405 && strcmp(body_of(&c), "") == 0, "HEAD 405 has no body: %s", c.buf);
    serve(&site, &c, "GET /hello HTTP/1.1\r\n" H "Content-Length: 3\r\n\r\n", NULL);
    CHECK(status_of(&c) == 400, "body: %d", status_of(&c));
    serve(&site, &c, "GET /hello HTTP/1.1\r\n" H "Transfer-Encoding: chunked\r\n\r\n", NULL);
    CHECK(status_of(&c) == 400, "te: %d", status_of(&c));
    serve(&site, &c, "GET /hello HTTP/2.0\r\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 505, "505: %d", status_of(&c));
    serve(&site, &c, "GET /hello HTTP/1.1\n" H "\r\n", NULL);
    CHECK(status_of(&c) == 400, "bare LF: %d", status_of(&c));
    {
        static char big[OK_HTTP_MAX_HEAD + 64];
        memset(big, 'a', sizeof big - 1);
        memcpy(big, "GET / HTTP/1.1\r\nX-Big: ", 23);
        serve(&site, &c, big, NULL);
        CHECK(status_of(&c) == 431, "431: %d", status_of(&c));
    }

    /* Incremental parser: NEED_MORE until the head completes, then the answer. */
    {
        const char *req = "GET /hello?inc HTTP/1.1\r\n" H "\r\n";
        ok_http_parser p;
        ok_http_out out;
        ok_http_parser_init(&p);
        conn_reset(&c, &out);
        size_t n = strlen(req), i;
        rc = OK_HTTP_NEED_MORE;
        for (i = 1; i <= n && rc == OK_HTTP_NEED_MORE; i++)
            rc = ok_http_serve(&site, &p, &out, req, i, &head_len);
        CHECK(rc == OK_HTTP_DONE && i - 1 == n && strcmp(body_of(&c), "hello inc\n") == 0,
              "incremental: rc=%d at %zu/%zu: %s", rc, i - 1, n, c.buf);
    }

    /* WebSocket upgrade: 101 with the RFC 6455 accept, trailing bytes handed back; 426 otherwise. */
    {
        const char *ws = "GET /ws HTTP/1.1\r\n" H "Upgrade: websocket\r\nConnection: keep-alive, Upgrade\r\n"
                         "Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\nFRAME";
        rc = serve(&site, &c, ws, &head_len);
        CHECK(rc == OK_HTTP_UPGRADED && status_of(&c) == 101 &&
              has_line(&c, "Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=") &&
              strcmp(ws + head_len, "FRAME") == 0, "ws: rc=%d %s", rc, c.buf);
        serve(&site, &c, "GET /ws HTTP/1.1\r\n" H "\r\n", NULL);
        CHECK(status_of(&c) == 426 && has_line(&c, "Upgrade: websocket"), "426: %s", c.buf);
    }

    /* Response formatting refuses header injection and OkCore-owned headers. */
    {
        char head[OK_HTTP_MAX_RESPONSE_HEAD];
        const ok_http_field bad1[] = { { "X-A", "x\r\nSet-Cookie: y" } };
        const ok_http_field bad2[] = { { "Content-Length", "1" } };
        const ok_http_field good[] = { { "ETag", "\"v1\"" } };
        CHECK(ok_http_format_head(head, sizeof head, 200, "text/plain", 0, bad1, 1) == 0, "CRLF field accepted");
        CHECK(ok_http_format_head(head, sizeof head, 200, "text/plain", 0, bad2, 1) == 0, "owned field accepted");
        CHECK(ok_http_format_head(head, sizeof head, 99, "text/plain", 0, NULL, 0) == 0, "status 99 accepted");
        size_t n = ok_http_format_head(head, sizeof head, 200, "text/plain", 5, good, 1);
        CHECK(n > 0 && memcmp(head, "HTTP/1.1 200 OK\r\n", 17) == 0 && memcmp(head + n - 4, "\r\n\r\n", 4) == 0,
              "format_head: %zu", n);
        ok_http_out out;
        conn_reset(&c, &out);
        c.fail_writes = 1;
        CHECK(ok_http_respond(&out, 200, "text/plain", "x", 1, NULL, 0) == -1 && out.error, "write error not latched");
    }

    /* Utilities. */
    CHECK(strcmp(ok_http_content_type("/a/b.CSS"), "text/css; charset=utf-8") == 0, "css type");
    CHECK(strcmp(ok_http_content_type("/a/b.bin"), "application/octet-stream") == 0, "default type");
    {
        const ok_http_type extra[] = { { ".webp", "image/webp" } };
        CHECK(strcmp(ok_http_content_type_ex("/x.webp", extra, 1), "image/webp") == 0, "extra type");
    }
    CHECK(strcmp(ok_http_reason(404), "Not Found") == 0, "reason");
    CHECK(ok_http_path_ok((ok_http_str){ "/a/b.js", 7 }) && !ok_http_path_ok((ok_http_str){ "/a//b", 5 }),
          "path_ok");
    CHECK(ok_http_route_match(routes, 4, (ok_http_str){ "/api/q", 6 }) == &routes[1], "route_match");

    if (fails) { fprintf(stderr, "http_host: %d check(s) failed\n", fails); return 1; }
    printf("http_host: ok (OK_HTTP_VERSION %s)\n", OK_HTTP_VERSION);
    return 0;
}
