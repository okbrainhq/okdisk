#include "http.h"
#include "vendor/picohttpparser/picohttpparser.h"

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <limits.h>
#include <poll.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/socket.h>
#include <time.h>
#include <unistd.h>

#define HEAD_CAP 16384
#define FIELD_CAP 64
#define XML_CAP 65536
#define MAX_REQUESTS 100
#define READ_MS 10000
#define UPLOAD_MS 120000
#define CHUNK_LINE_CAP 1024
#define CHUNK_COUNT_CAP (UINT64_C(1) << 20)
#define WRITE_MS 120000
#define READ_ALLOW "Allow: OPTIONS, PROPFIND, HEAD, GET\r\n"
#define WRITE_ALLOW "Allow: OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK\r\n"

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
    case 201: return "Created";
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
    case 411: return "Length Required";
    case 412: return "Precondition Failed";
    case 413: return "Content Too Large";
    case 414: return "URI Too Long";
    case 415: return "Unsupported Media Type";
    case 416: return "Range Not Satisfiable";
    case 417: return "Expectation Failed";
    case 421: return "Misdirected Request";
    case 422: return "Unprocessable Content";
    case 423: return "Locked";
    case 424: return "Failed Dependency";
    case 431: return "Request Header Fields Too Large";
    case 500: return "Internal Server Error";
    case 501: return "Not Implemented";
    case 503: return "Service Unavailable";
    case 505: return "HTTP Version Not Supported";
    case 507: return "Insufficient Storage";
    case 508: return "Loop Detected";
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

/* The low bit is writable, the other bits are its generation. A body received
 * across a disable/re-enable cycle may not become a new mutation. */
static _Atomic uint64_t mode;
static atomic_int draining;
static int loopback_only;
static uint64_t upload_cap;
static _Atomic uint64_t staged, upload_id;
static char scratch[PATH_MAX];

int nd_is_writable(void)
{
    return (int)(atomic_load(&mode) & 1);
}

/* Startup and mode transitions have one writer (main). */
void nd_http_set_writable(int writable)
{
    uint64_t old = atomic_load(&mode);
    if ((int)(old & 1) != !!writable) atomic_store(&mode, old + 1);
}

void nd_http_begin_drain(void)
{
    atomic_store(&draining, 1);
    nd_http_set_writable(0);
}

int nd_http_init(int loopback, uint64_t max_bytes, int writable)
{
    const char *tmp = getenv("TMPDIR");
    char dir[PATH_MAX];
    if (!realpath(tmp && *tmp ? tmp : "/tmp", dir)) return -1;
    int n = snprintf(scratch, sizeof scratch, "%s/okdisk-dav.XXXXXX", dir);
    /* Leave room for the fixed upload suffix and the terminating NUL. */
    if (n < 0 || (size_t)n + sizeof "/put-0000000000000000" > sizeof scratch) {
        errno = ENAMETOOLONG;
        return -1;
    }
    if (!mkdtemp(scratch)) return -1;
    loopback_only = loopback;
    upload_cap = max_bytes;
    nd_http_set_writable(writable);
    return 0;
}

void nd_http_cleanup(void)
{
    if (rmdir(scratch)) perror("DAV remove scratch directory");
}

static int local_host(const char *host)
{
    char name[INET6_ADDRSTRLEN];
    const char *end, *port;
    if (*host == '[') {
        end = strchr(++host, ']');
        if (!end || (end[1] && end[1] != ':')) return 0;
        port = end + 1;
    } else {
        end = host + strcspn(host, ":");
        port = end;
    }
    size_t n = (size_t)(end - host);
    if (n >= sizeof name) return 0;
    memcpy(name, host, n);
    name[n] = 0;
    if (port != end) {
        struct in6_addr ip;
        if (inet_pton(AF_INET6, name, &ip) != 1 || !IN6_IS_ADDR_LOOPBACK(&ip)) return 0;
    } else if (strcasecmp(name, "localhost")) {
        struct in_addr ip;
        if (inet_pton(AF_INET, name, &ip) != 1 || (ntohl(ip.s_addr) >> 24) != 127) return 0;
    }
    if (!*port) return 1;
    size_t digits = strlen(++port);
    unsigned value = 0;
    if (!digits || digits > 5) return 0;
    for (; *port; ++port) {
        if (*port < '0' || *port > '9') return 0;
        value = value * 10 + (unsigned)(*port - '0');
    }
    return value && value <= 65535;
}

struct framing { uint64_t length; int chunked, put, mutation, expect; };

static int validate(nd_conn *c, nd_request *r, struct framing *f, uint64_t generation)
{
    const char *host = nd_header(r, "Host"), *site = nd_header(r, "Sec-Fetch-Site");
    const char *cl = nd_header(r, "Content-Length"), *te = nd_header(r, "Transfer-Encoding");
    const char *expect = nd_header(r, "Expect"), *conn = nd_header(r, "Connection");
    const char *encoding = nd_header(r, "Content-Encoding");
    const char *m = r->method;
    int propfind = !strcmp(m, "PROPFIND"), options = !strcmp(m, "OPTIONS");
    int xml = propfind || !strcmp(m, "PROPPATCH") || !strcmp(m, "LOCK");
    f->put = !strcmp(m, "PUT");
    f->mutation = f->put || (xml && !propfind) || !strcmp(m, "MKCOL") ||
                  !strcmp(m, "DELETE") || !strcmp(m, "MOVE") || !strcmp(m, "COPY") ||
                  !strcmp(m, "UNLOCK");
    c->head = !strcmp(m, "HEAD");
    if (!host || !*host) return 400;
    if (nd_header(r, "Origin") || (site && strcasecmp(site, "none") && strcasecmp(site, "same-origin"))) return 403;
    if (loopback_only && !local_host(host)) return 421;
    if (*r->target != '/' && !(options && !strcmp(r->target, "*"))) return 400;
    if (te && cl) return 400;
    if (nd_header(r, "Upgrade") || nd_header(r, "Trailer")) return 400;
    if (!propfind && !options && !c->head && strcmp(m, "GET") && !f->mutation) return 405;
    if (f->mutation && !(generation & 1)) return 405;
    if (f->put && nd_header(r, "Content-Range")) return 400; /* No partial PUT. */
    if (encoding && strcasecmp(encoding, "identity")) return 415;
    if (te) {
        if (!xml && !f->put) return 400;
        if (strcasecmp(te, "chunked")) return 501;
        f->chunked = 1;
    }
    if (cl) {
        uint64_t cap = f->put ? upload_cap : XML_CAP;
        if (!*cl) return 400;
        for (; *cl; ++cl) {
            if (*cl < '0' || *cl > '9') return 400;
            unsigned d = (unsigned)(*cl - '0');
            if (f->length > cap / 10 || (f->length == cap / 10 && d > cap % 10)) return 413;
            f->length = f->length * 10 + d;
        }
        if (f->length && !xml && !f->put) return 400;
        r->body_len = (size_t)f->length;
    }
    if (f->put && !cl && !te) return 411;
    if (expect && (strcasecmp(expect, "100-continue") || (!f->length && !f->chunked))) return 417;
    f->expect = expect != NULL;
    /* Conservative for unknown/multiple connection options: finish then close. */
    if (conn && strcasecmp(conn, "keep-alive")) c->close_after = 1;
    return 0;
}

struct upload { char path[PATH_MAX]; int fd; uint64_t reserved; };

static int reserve(struct upload *u, uint64_t len)
{
    uint64_t used = atomic_load(&staged);
    do {
        if (len > upload_cap - used) return 507;
    } while (!atomic_compare_exchange_weak(&staged, &used, used + len));
    u->reserved += len;
    return 0;
}

static int upload_open(struct upload *u, uint64_t len)
{
    int status = reserve(u, len);
    if (status) return status;
    int n = snprintf(u->path, sizeof u->path, "%s/put-%016" PRIx64,
                     scratch, atomic_fetch_add(&upload_id, 1));
    if (n >= 0 && (size_t)n < sizeof u->path)
        u->fd = open(u->path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0600);
    if (u->fd >= 0) return 0;
    u->path[0] = 0; /* Do not unlink a name we did not create. */
    return 507;
}

static void upload_cleanup(struct upload *u)
{
    if (u->fd >= 0) close(u->fd);
    if (*u->path && unlink(u->path) && errno != ENOENT) {
        perror("DAV unlink upload");
        return; /* Keep these bytes charged if the file could not be removed. */
    }
    if (u->reserved) atomic_fetch_sub(&staged, u->reserved);
}

/* Separate wire buffer so parsed header pointers survive streaming. Bytes
 * after a body stay here for the next request, not in the body sink. */
struct input {
    unsigned char data[HEAD_CAP];
    size_t pos, end;
    int fd, mutation;
    int64_t deadline;
    uint64_t generation;
};

static int input_allowed(const struct input *in)
{
    if (atomic_load(&draining)) return 503;
    if (in->mutation && atomic_load(&mode) != in->generation) return 405;
    return 0;
}

static int fill(struct input *in)
{
    int status = input_allowed(in);
    if (status) return status;
    int64_t now = now_ms();
    if (now >= in->deadline) return 408;
    if (in->pos < in->end) return 0;
    int64_t idle = now + READ_MS;
    ssize_t n = transfer(in->fd, in->data, sizeof in->data, 0,
                         idle < in->deadline ? idle : in->deadline);
    if (n <= 0) return n < 0 && errno == ETIMEDOUT ? 408 : -1;
    in->pos = 0;
    in->end = (size_t)n;
    return input_allowed(in);
}

static int byte(struct input *in, unsigned char *out)
{
    int status = fill(in);
    if (!status) *out = in->data[in->pos++];
    return status;
}

static int crlf(struct input *in)
{
    unsigned char ch;
    int status = byte(in, &ch);
    if (status) return status;
    if (ch != '\r') return 400;
    status = byte(in, &ch);
    return status ? status : ch == '\n' ? 0 : 400;
}

static int copy_bytes(struct input *in, struct upload *u, unsigned char *xml, uint64_t len)
{
    while (len) {
        int status = fill(in);
        if (status) return status;
        size_t n = in->end - in->pos;
        if (n > len) n = (size_t)len;
        if (u) {
            ssize_t written = write(u->fd, in->data + in->pos, n);
            if (written < 0 && errno == EINTR) continue;
            if (written <= 0) return 507;
            n = (size_t)written;
        } else {
            memcpy(xml, in->data + in->pos, n);
            xml += n;
        }
        in->pos += n;
        len -= n;
    }
    return 0;
}

static int hex_digit(unsigned char c)
{
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

static int token(unsigned char c)
{
    return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
           (c && strchr("!#$%&'*+-.^_`|~", c));
}

static const unsigned char *skip_space(const unsigned char *p)
{
    while (*p == ' ' || *p == '\t') ++p;
    return p;
}

static int extensions(const unsigned char *p)
{
    while (*p) {
        p = skip_space(p);
        if (*p++ != ';') return 0;
        p = skip_space(p);
        if (!token(*p)) return 0;
        do ++p; while (token(*p));
        const unsigned char *eq = skip_space(p);
        if (*eq != '=') continue;
        p = skip_space(eq + 1);
        if (*p == '"') {
            while (*++p != '"') {
                if (*p == '\\') ++p;
                if (!*p) return 0;
            }
            ++p;
        } else {
            if (!token(*p)) return 0;
            do ++p; while (token(*p));
        }
    }
    return 1;
}

static int chunk_size(struct input *in, uint64_t cap, uint64_t *len)
{
    unsigned char line[CHUNK_LINE_CAP], ch;
    size_t n = 0;
    int status;
    for (;;) {
        if ((status = byte(in, &ch))) return status;
        if (ch == '\r') break;
        if (n == sizeof line - 1 || (ch < ' ' && ch != '\t') || ch == 127) return 400;
        line[n++] = ch;
    }
    if ((status = byte(in, &ch))) return status;
    if (ch != '\n') return 400;
    line[n] = 0;
    const unsigned char *p = line;
    int d = hex_digit(*p);
    if (d < 0) return 400;
    *len = 0;
    do {
        if (*len > cap / 16 || (*len == cap / 16 && (unsigned)d > cap % 16)) return 413;
        *len = *len * 16 + (unsigned)d;
        d = hex_digit(*++p);
    } while (d >= 0);
    return extensions(p) ? 0 : 400;
}

static int receive_body(struct input *in, const struct framing *f, struct upload *u,
                        unsigned char *xml, size_t *size)
{
    if (!f->chunked) return copy_bytes(in, u, xml, f->length);
    uint64_t cap = f->put ? upload_cap : XML_CAP;
    for (uint64_t count = 0; ; ++count) {
        uint64_t len;
        int status = chunk_size(in, cap - *size, &len);
        if (status) return status;
        if (!len) return crlf(in); /* No trailers, including undeclared ones. */
        if (count == CHUNK_COUNT_CAP) return 413;
        if (u && (status = reserve(u, len))) return status;
        if ((status = copy_bytes(in, u, u ? NULL : xml + *size, len))) return status;
        *size += (size_t)len;
        if ((status = crlf(in))) return status;
    }
}

static void reject(nd_conn *c, int status)
{
    c->close_after = 1;
    nd_begin(c, status, NULL, 0, status == 405 ? (nd_is_writable() ? WRITE_ALLOW : READ_ALLOW) : NULL);
}

void nd_serve(int fd)
{
    char buf[HEAD_CAP];
    unsigned char xml[XML_CAP];
    size_t used = 0;
    for (int i = 1; i <= MAX_REQUESTS && !atomic_load(&draining); ++i) {
        nd_conn c = {.fd = fd, .close_after = i == MAX_REQUESTS};
        nd_request r = {0};
        struct nd_field fields[FIELD_CAP];
        struct framing framing = {0};
        size_t prev = 0, consumed = 0;
        int status = -2;
        int64_t start = now_ms(), deadline = start + READ_MS;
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
        uint64_t generation = atomic_load(&mode);
        if (!status) status = validate(&c, &r, &framing, generation);
        struct input in = {.fd = fd, .mutation = framing.mutation, .generation = generation,
                           .deadline = framing.put ? start + UPLOAD_MS : deadline};
        if (!status) status = input_allowed(&in);
        if (!status) status = nd_preflight(&r);
        if (status) { reject(&c, status); return; }
        in.end = used - consumed;
        memcpy(in.data, buf + consumed, in.end);
        struct upload upload = {.fd = -1};
        if (framing.put) status = upload_open(&upload, framing.length);
        if (!status) status = input_allowed(&in);
        if (!status && framing.expect) {
            static const char interim[] = "HTTP/1.1 100 Continue\r\n\r\n";
            c.deadline = in.deadline;
            if (send_all(&c, interim, sizeof interim - 1)) status = -1;
        }
        if (!status) status = receive_body(&in, &framing, framing.put ? &upload : NULL, xml, &r.body_len);
        if (upload.fd >= 0) {
            if (close(upload.fd) && !status) status = 507;
            upload.fd = -1;
        }
        if (!status) {
            if (framing.put) r.upload_path = upload.path;
            else if (r.body_len) r.body = xml;
            status = input_allowed(&in);
            if (!status && framing.mutation) status = nd_preflight(&r);
            if (!status) status = input_allowed(&in);
            if (!status && (framing.put || framing.chunked || framing.length) && now_ms() >= in.deadline) status = 408;
        }
        int rc = status ? -1 : nd_handle(&c, &r);
        upload_cleanup(&upload);
        if (status > 0) reject(&c, status);
        if (rc || !c.started || c.failed || c.remaining || c.close_after) return;
        used = in.end - in.pos;
        memcpy(buf, in.data + in.pos, used);
    }
}
