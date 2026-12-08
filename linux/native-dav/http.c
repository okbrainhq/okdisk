#include "http.h"
#include "vendor/picohttpparser/picohttpparser.h"

#include <errno.h>
#include <inttypes.h>
#include <poll.h>
#include <stdio.h>
#include <string.h>
#include <strings.h>
#include <sys/socket.h>
#include <time.h>

#define HEAD_CAP 16384
#define FIELD_CAP 64
#define XML_CAP 65536
#define MAX_REQUESTS 100
#define READ_MS 10000
#define WRITE_MS 120000
#define ALLOW "Allow: OPTIONS, PROPFIND, HEAD, GET\r\n"

struct nd_field { const char *name, *value; };
struct nd_conn {
    int fd, close_after, head, started, no_body, failed;
    uint64_t remaining;
    int64_t deadline;
};

static int64_t now_ms(void)
{
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return (int64_t)t.tv_sec * 1000 + t.tv_nsec / 1000000;
}

/* Nonblocking sockets: neither progress nor interruptions extend the deadline. */
static ssize_t transfer(int fd, void *buf, size_t len, int writing, int64_t deadline)
{
    struct pollfd p = {fd, writing ? POLLOUT : POLLIN, 0};
    for (;;) {
        int64_t left = deadline - now_ms();
        if (left <= 0) { errno = ETIMEDOUT; return -1; }
        int ready = poll(&p, 1, (int)left);
        if (ready == 0) { errno = ETIMEDOUT; return -1; }
        if (ready < 0) { if (errno == EINTR) continue; return -1; }
        ssize_t n = writing ? send(fd, buf, len, 0) : recv(fd, buf, len, 0);
        if (n < 0 && (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK)) continue;
        return n;
    }
}

static int send_all(nd_conn *c, const void *buf, size_t len)
{
    const unsigned char *p = buf;
    while (len) {
        ssize_t n = transfer(c->fd, (void *)p, len, 1, c->deadline);
        if (n <= 0) { c->failed = 1; return -1; }
        p += n;
        len -= (size_t)n;
    }
    return 0;
}

static const char *reason(int status)
{
    switch (status) {
    case 200: return "OK";
    case 204: return "No Content";
    case 206: return "Partial Content";
    case 207: return "Multi-Status";
    case 301: return "Moved Permanently";
    case 304: return "Not Modified";
    case 400: return "Bad Request";
    case 403: return "Forbidden";
    case 404: return "Not Found";
    case 405: return "Method Not Allowed";
    case 408: return "Request Timeout";
    case 409: return "Conflict";
    case 412: return "Precondition Failed";
    case 413: return "Content Too Large";
    case 414: return "URI Too Long";
    case 415: return "Unsupported Media Type";
    case 416: return "Range Not Satisfiable";
    case 417: return "Expectation Failed";
    case 421: return "Misdirected Request";
    case 431: return "Request Header Fields Too Large";
    case 500: return "Internal Server Error";
    case 501: return "Not Implemented";
    case 503: return "Service Unavailable";
    case 505: return "HTTP Version Not Supported";
    case 507: return "Insufficient Storage";
    default: return "Status";
    }
}

int nd_begin(nd_conn *c, int status, const char *type, uint64_t length, const char *extra)
{
    char head[HEAD_CAP], framing[64] = "", date[64] = "";
    time_t now = time(NULL);
    struct tm utc;
    if (gmtime_r(&now, &utc))
        strftime(date, sizeof date, "Date: %a, %d %b %Y %H:%M:%S GMT\r\n", &utc);
    if (c->started || c->failed || status < 200 || status > 599) goto fail;
    c->started = 1;
    c->no_body = c->head || status == 204 || status == 304;
    c->remaining = c->no_body ? 0 : length;
    if (status != 204 && status != 304)
        snprintf(framing, sizeof framing, "Content-Length: %" PRIu64 "\r\n", length);
    int n = snprintf(head, sizeof head, "HTTP/1.1 %d %s\r\n%s%s%s%s%s%s%s\r\n",
                     status, reason(status), date, framing, type ? "Content-Type: " : "",
                     type ? type : "", type ? "\r\n" : "", extra ? extra : "",
                     c->close_after ? "Connection: close\r\n" : "");
    if (n < 0 || (size_t)n >= sizeof head) goto fail;
    c->deadline = now_ms() + WRITE_MS;
    return send_all(c, head, (size_t)n);
fail:
    c->failed = 1;
    return -1;
}

int nd_write(nd_conn *c, const void *buf, size_t n)
{
    if (!c->started || c->failed) goto fail;
    if (c->no_body) return 0;
    if (n > c->remaining) goto fail;
    c->remaining -= n;
    return send_all(c, buf, n);
fail:
    c->failed = 1;
    return -1;
}

const char *nd_header(const nd_request *r, const char *name)
{
    for (size_t i = 0; i < r->field_count; ++i)
        if (!strcasecmp(name, r->fields[i].name)) return r->fields[i].value;
    return NULL;
}

/* Modify only separators *inside* the consumed header. Body and pipelined
 * bytes behind it must survive until after dispatch. */
static int parse(char *buf, size_t used, size_t prev, nd_request *r, struct nd_field *fields,
                 size_t *consumed)
{
    struct phr_header h[FIELD_CAP];
    const char *method, *path;
    size_t mlen, plen, count = FIELD_CAP;
    int minor;
    int n = phr_parse_request(buf, used, &method, &mlen, &path, &plen, &minor, h, &count, prev);
    if (n == -2) return used == HEAD_CAP ? 431 : -2;
    if (n < 0) return 400;
    if (minor != 1) return 505;
    if (method != buf || path != method + mlen + 1 || path[plen + 1] != 'H') return 400;
    for (int i = 0; i < n; ++i) {
        if (buf[i] == '\n' && (!i || buf[i-1] != '\r')) return 400;
        if (buf[i] == '\r' && (i+1 >= n || buf[i+1] != '\n')) return 400;
    }
    ((char *)method)[mlen] = 0;
    ((char *)path)[plen] = 0;
    r->method = method;
    r->target = path;
    r->fields = fields;
    for (size_t i = 0; i < count; ++i) {
        if (!h[i].name) return 400; /* obs-fold */
        ((char *)h[i].name)[h[i].name_len] = 0;
        ((char *)h[i].value)[h[i].value_len] = 0;
        /* No lossy first/last-wins header lookup, including CL and Host. */
        if (nd_header(r, h[i].name)) return 400;
        fields[i] = (struct nd_field){h[i].name, h[i].value};
        ++r->field_count;
    }
    *consumed = (size_t)n;
    return 0;
}

static int local_host(const char *host)
{
    size_t n = strcspn(host, ":");
    if (!((n == 9 && !strncasecmp(host, "localhost", n)) ||
          (n == 9 && !strncmp(host, "127.0.0.1", n)))) return 0;
    if (!host[n]) return 1;
    const char *port = host + n + 1;
    size_t digits = strlen(port);
    unsigned value = 0;
    if (!digits || digits > 5) return 0;
    for (; *port; ++port) {
        if (*port < '0' || *port > '9') return 0;
        value = value * 10 + (unsigned)(*port - '0');
    }
    return value && value <= 65535;
}

static int preflight(nd_conn *c, nd_request *r, int *send_continue)
{
    const char *host = nd_header(r, "Host"), *site = nd_header(r, "Sec-Fetch-Site");
    const char *cl = nd_header(r, "Content-Length"), *te = nd_header(r, "Transfer-Encoding");
    const char *expect = nd_header(r, "Expect"), *conn = nd_header(r, "Connection");
    int propfind = !strcmp(r->method, "PROPFIND"), options = !strcmp(r->method, "OPTIONS");
    c->head = !strcmp(r->method, "HEAD");
    if (!host || !*host) return 400;
    if (!local_host(host)) return 421;
    if (nd_header(r, "Origin") || (site && strcasecmp(site, "none") && strcasecmp(site, "same-origin"))) return 403;
    if (*r->target != '/' && !(options && !strcmp(r->target, "*"))) return 400;
    if (te && cl) return 400;
    if (!propfind && !options && !c->head && strcmp(r->method, "GET")) return 405;
    if (te) return 501; /* XML requests require explicit length; no chunk/trailer decoder. */
    if (cl) {
        if (!*cl) return 400;
        size_t len = 0;
        for (; *cl; ++cl) {
            if (*cl < '0' || *cl > '9') return 400;
            len = len * 10 + (size_t)(*cl - '0');
            if (len > XML_CAP) return 413;
        }
        if (len && !propfind) return 400;
        r->body_len = len;
    }
    if (nd_header(r, "Upgrade") || nd_header(r, "Trailer")) return 400;
    if (nd_header(r, "Content-Encoding") && strcasecmp(nd_header(r, "Content-Encoding"), "identity")) return 415;
    if (expect && (strcasecmp(expect, "100-continue") || !r->body_len)) return 417;
    *send_continue = expect != NULL;
    /* Conservative for unknown/multiple connection options: finish then close. */
    if (conn && strcasecmp(conn, "keep-alive")) c->close_after = 1;
    return 0;
}

static void reject(nd_conn *c, int status)
{
    c->close_after = 1;
    nd_begin(c, status, NULL, 0, status == 405 ? ALLOW : NULL);
}

void nd_serve(int fd)
{
    char buf[HEAD_CAP];
    unsigned char body[XML_CAP];
    size_t used = 0;
    for (int i = 1; i <= MAX_REQUESTS; ++i) {
        nd_conn c = {.fd = fd, .close_after = i == MAX_REQUESTS};
        nd_request r = {0};
        struct nd_field fields[FIELD_CAP];
        size_t prev = 0, consumed = 0;
        int status = -2, expect = 0;
        int64_t deadline = now_ms() + READ_MS;
        for (;;) {
            if (used) status = parse(buf, used, prev, &r, fields, &consumed);
            if (status != -2) break;
            prev = used;
            ssize_t n = transfer(fd, buf + used, sizeof buf - used, 0, deadline);
            if (n <= 0) {
                if (used && n < 0 && errno == ETIMEDOUT) reject(&c, 408);
                return;
            }
            used += (size_t)n;
        }
        if (!status) status = preflight(&c, &r, &expect);
        if (status) { reject(&c, status); return; }
        if (r.body_len) {
            size_t have = used - consumed;
            if (have > r.body_len) have = r.body_len;
            memcpy(body, buf + consumed, have);
            consumed += have;
            if (expect) {
                static const char interim[] = "HTTP/1.1 100 Continue\r\n\r\n";
                c.deadline = deadline;
                if (send_all(&c, interim, sizeof interim - 1)) return;
            }
            while (have < r.body_len) {
                ssize_t n = transfer(fd, body + have, r.body_len - have, 0, deadline);
                if (n <= 0) { if (n < 0 && errno == ETIMEDOUT) reject(&c, 408); return; }
                have += (size_t)n;
            }
            r.body = body;
        }
        if (nd_handle(&c, &r) || !c.started || c.failed || c.remaining || c.close_after) return;
        used -= consumed;
        memmove(buf, buf + consumed, used);
    }
}
