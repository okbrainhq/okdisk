#include "client.h"
#include "web_assets.h"

#include <CommonCrypto/CommonDigest.h>
#include <errno.h>
#include <poll.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <unistd.h>

#define JSON_MAX (8u * 1024 * 1024)
#define FILE_MAX (1024ull * 1024 * 1024)
#define JSON_REQUEST_MAX (64u * 1024)
#define UPLOAD_BLOCK (64u * 1024)
#define UPLOAD_IDLE_MS 30000
#define UPLOAD_MAX_MS 300000
#define HEAD_MAX (16 * 1024)
#define FORM_MAX (8 * 1024)
#define TYPE_JSON "application/json; charset=utf-8"
#define TYPE_FORM "application/x-www-form-urlencoded"

struct http {
    char data[HEAD_MAX + 1];
    size_t used, consumed;
    char *line, *host, *origin, *fetch_site, *token, *length, *type, *transfer, *encoding,
        *expect, *sha, *key, *generation, *degraded, *unknown, *retry, *range, *content_range;
    bool multiple_ranges, if_range, hop_range, multiple_content_ranges;
};

static ssize_t recv_until(int fd, void *buf, size_t len, uint64_t end) {
    for (;;) {
        if (stopping || now_ms() >= end) { errno = ETIMEDOUT; return -1; }
        ssize_t n = recv(fd, buf, len, 0);
        if (n >= 0) return n;
        if (errno == EINTR) continue;
        if ((errno != EAGAIN && errno != EWOULDBLOCK) || wait_fd(fd, POLLIN, end) != 0) return -1;
    }
}

static bool send_until(int fd, const void *buf, size_t len, uint64_t end) {
    const char *p = buf;
    while (len) {
        if (stopping || now_ms() >= end) return false;
        ssize_t n = send(fd, p, len, 0);
        if (n > 0) { len -= (size_t)n; p += n; }
        else if (n < 0 && errno == EINTR) continue;
        else if (n == 0 || (errno != EAGAIN && errno != EWOULDBLOCK) || wait_fd(fd, POLLOUT, end) != 0) return false;
    }
    return true;
}

/* An early reply can leave input outstanding. Send FIN before close and give
 * the peer a short, bounded window to receive the reply without a TCP reset. */
static void end_with_unread_body(int fd) {
    if (shutdown(fd, SHUT_WR) != 0) return;
    uint64_t end = now_ms() + 250;
    char discard[8192];
    for (size_t left = 4 * UPLOAD_BLOCK; left;) {
        size_t want = left < sizeof(discard) ? left : sizeof(discard);
        ssize_t n = recv_until(fd, discard, want, end);
        if (n <= 0) break;
        left -= (size_t)n;
    }
}

static bool field_name(const char *s) {
    const char *allowed = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!#$%&'*+-.^_`|~";
    return *s && strspn(s, allowed) == strlen(s);
}

static bool header_ascii(const char *s) {
    for (; *s; ++s) if (*s != '\t' && ((unsigned char)*s < 32 || (unsigned char)*s > 126)) return false;
    return true;
}

static bool connection_names_range(const char *s) {
    for (;;) {
        s += strspn(s, " \t");
        size_t n = strcspn(s, ",");
        const char *tail = s + n;
        while (tail > s && (tail[-1] == ' ' || tail[-1] == '\t')) --tail;
        if (tail - s == 5 && !strncasecmp(s, "Range", 5)) return true;
        if (!s[n]) return false;
        s += n + 1;
    }
}

/* A single bounded, strictly framed message. No folded headers, chunking or
 * keep-alive. The first body bytes, if read with the header, remain in h->data. */
static bool read_head(int fd, struct http *h, uint64_t end, bool upstream) {
    char *boundary = NULL;
    while (!boundary && h->used < HEAD_MAX) {
        size_t scan = h->used > 3 ? h->used - 3 : 0;
        ssize_t n = recv_until(fd, h->data + h->used, HEAD_MAX - h->used, end);
        if (n <= 0) return false;
        h->used += (size_t)n;
        h->data[h->used] = '\0';
        boundary = strstr(h->data + scan, "\r\n\r\n");
    }
    if (!boundary || memchr(h->data, 0, (size_t)(boundary - h->data))) return false;
    h->consumed = (size_t)(boundary - h->data) + 4;
    boundary[2] = '\0';
    char *p = strstr(h->data, "\r\n");
    *p = '\0';
    h->line = h->data;
    if (!header_ascii(h->line)) return false;
    p += 2;
    const struct { const char *name; char **value; } fields[] = {
        {"Host", &h->host}, {"Origin", &h->origin}, {"Sec-Fetch-Site", &h->fetch_site},
        {"X-OKDisk-UI-Token", &h->token}, {"Content-Type", &h->type}, {"Content-Length", &h->length},
        {"Transfer-Encoding", &h->transfer}, {"Content-Encoding", &h->encoding}, {"Expect", &h->expect},
        {"X-Content-SHA256", &h->sha}, {"Idempotency-Key", &h->key}, {"X-OKDisk-Generation", &h->generation},
        {"X-OKDisk-Degraded", &h->degraded}, {"X-OKDisk-Latest-Unknown", &h->unknown}, {"Retry-After", &h->retry}
    };
    while (*p) {
        char *next = strstr(p, "\r\n");
        if (!next) return false;
        *next = '\0';
        char *colon = strchr(p, ':');
        if (!colon) return false;
        *colon++ = '\0';
        if (!field_name(p) || !header_ascii(colon)) return false;
        while (*colon == ' ' || *colon == '\t') ++colon;
        char *tail = next;
        while (tail > colon && (tail[-1] == ' ' || tail[-1] == '\t')) *--tail = '\0';
        if (upstream && !strcasecmp(p, "Content-Range")) {
            h->multiple_content_ranges = h->content_range != NULL;
            h->content_range = colon;
        } else if (!upstream && !strcasecmp(p, "Range")) {
            h->multiple_ranges = h->range != NULL;
            h->range = colon;
        } else if (!upstream && !strcasecmp(p, "If-Range")) h->if_range = true;
        else if (!upstream && !strcasecmp(p, "Connection")) h->hop_range |= connection_names_range(colon);
        for (size_t i = 0; i < sizeof(fields) / sizeof(fields[0]); ++i) {
            if (!strcasecmp(p, fields[i].name)) {
                if (*fields[i].value) return false;
                *fields[i].value = colon;
                break;
            }
        }
        p = next + 2;
    }
    return true;
}

static bool media(const char *s, const char *type) {
    size_t n = strlen(type);
    return s && !strncasecmp(s, type, n) && (s[n] == '\0' || s[n] == ';');
}

static const char *reason(int status) {
    switch (status) {
    case 200: return "OK";
    case 201: return "Created";
    case 202: return "Accepted";
    case 206: return "Partial Content";
    case 400: return "Bad Request";
    case 403: return "Forbidden";
    case 404: return "Not Found";
    case 405: return "Method Not Allowed";
    case 408: return "Request Timeout";
    case 409: return "Conflict";
    case 411: return "Length Required";
    case 413: return "Content Too Large";
    case 415: return "Unsupported Media Type";
    case 416: return "Range Not Satisfiable";
    case 417: return "Expectation Failed";
    case 421: return "Misdirected Request";
    case 500: return "Internal Server Error";
    case 502: return "Bad Gateway";
    case 503: return "Service Unavailable";
    case 504: return "Gateway Timeout";
    case 507: return "Insufficient Storage";
    default: return "Upstream Error";
    }
}

static bool reply_head(int fd, int status, const char *type, uint64_t len, const char *extra, uint64_t end) {
    /* no-referrer can turn Origin into null on the UI's same-origin POSTs. */
    char head[2048];
    int n = snprintf(head, sizeof(head), "HTTP/1.1 %d %s\r\nContent-Type: %s\r\nContent-Length: %llu\r\n"
        "Connection: close\r\nCache-Control: no-store, max-age=0\r\nX-Content-Type-Options: nosniff\r\n"
        "Cross-Origin-Resource-Policy: same-origin\r\nX-Frame-Options: DENY\r\nReferrer-Policy: same-origin\r\n"
        "Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; "
        "base-uri 'none'; frame-ancestors 'none'; form-action 'self'\r\n%s\r\n",
        status, reason(status), type, (unsigned long long)len, extra);
    return n > 0 && (size_t)n < sizeof(head) && send_until(fd, head, (size_t)n, end);
}

static void reply(int fd, int status, const char *type, const void *body, size_t len, const char *extra) {
    uint64_t end = now_ms() + 15000;
    if (reply_head(fd, status, type, len, extra, end) && send_until(fd, body, len, end) && status >= 400)
        end_with_unread_body(fd);
}

static void problem(int fd, int status, const char *code, const char *message, const char *extra) {
    char *buf = NULL;
    size_t len = 0;
    FILE *f = open_memstream(&buf, &len);
    if (!f) return;
    fputs("{\"error\":", f); json_string(f, code);
    fputs(",\"message\":", f); json_string(f, message);
    fputs("}\n", f);
    if (fclose(f) == 0) reply(fd, status, TYPE_JSON, buf, len, extra);
    free(buf);
}

#define PROBLEM(fd, status, code, message) problem(fd, status, code, message, "")

static void method_error(int fd, const char *allow) {
    char h[64];
    snprintf(h, sizeof(h), "Allow: %s\r\n", allow);
    problem(fd, 405, "method_not_allowed", "Method not allowed on this route", h);
}

static int connect_upstream(const struct endpoint *ep) {
    int fd = socket(ep->address.ss_family, SOCK_STREAM, 0);
    if (fd < 0) return -1;
    if (nonblocking(fd) == 0) {
        if (connect(fd, (const struct sockaddr *)&ep->address, ep->length) == 0) return fd;
        if (errno == EINPROGRESS && wait_fd(fd, POLLOUT, now_ms() + 5000) == 0) {
            int error = 0;
            socklen_t len = sizeof(error);
            if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &error, &len) == 0) {
                if (!error) return fd;
                errno = error;
            }
        }
    }
    int saved = errno;
    close(fd);
    errno = saved;
    return -1;
}

static bool read_body(int fd, const struct http *h, void *buf, size_t len, uint64_t end) {
    size_t n = h->used - h->consumed;
    if (n > len) return false;
    memcpy(buf, h->data + h->consumed, n);
    while (n < len) {
        ssize_t got = recv_until(fd, (char *)buf + n, len - n, end);
        if (got <= 0) return false;
        n += (size_t)got;
    }
    return true;
}

static bool write_file(int fd, const void *buf, size_t n) {
    while (n > 0) {
        ssize_t amt = write(fd, buf, n);
        if (amt < 0 && errno == EINTR) continue;
        if (amt <= 0) return false;
        n -= (size_t)amt;
        buf = (const char *)buf + amt;
    }
    return true;
}

static bool valid_sha(const char *s) {
    return s && strlen(s) == 64 && strspn(s, "0123456789abcdefABCDEF") == 64;
}

enum range_kind { CLOSED_RANGE, OPEN_RANGE, SUFFIX_RANGE };
struct byte_range {
    enum range_kind kind;
    uint64_t first, last;
};

static bool read_decimal(const char **s, uint64_t *value) {
    size_t n = strspn(*s, "0123456789");
    if (!n) return false;
    const char *p = *s;
    *s += n;
    while (n > 1 && *p == '0') { ++p; --n; }
    char digits[21]; /* at most 20 significant decimal digits */
    if (n >= sizeof(digits)) return false;
    memcpy(digits, p, n);
    digits[n] = '\0';
    return number(digits, UINT64_MAX, value);
}

static bool parse_range(const char *s, struct byte_range *r) {
    if (*s == '-') {
        ++s;
        r->kind = SUFFIX_RANGE;
        return read_decimal(&s, &r->last) && !*s;
    }
    if (!read_decimal(&s, &r->first) || *s++ != '-') return false;
    r->kind = *s ? CLOSED_RANGE : OPEN_RANGE;
    return !*s || (read_decimal(&s, &r->last) && !*s);
}

static bool parse_content_range(const struct http *h, bool unsatisfied, uint64_t *first, uint64_t *last, uint64_t *size) {
    const char *s = h->content_range;
    if (!s || h->multiple_content_ranges || strncasecmp(s, "bytes ", 6)) return false;
    s += 6;
    if (unsatisfied) {
        if (*s++ != '*') return false;
    } else if (!read_decimal(&s, first) || *s++ != '-' || !read_decimal(&s, last)) return false;
    return *s++ == '/' && read_decimal(&s, size) && !*s;
}

static bool matches_range(const struct byte_range *r, uint64_t first, uint64_t last, uint64_t size, uint64_t len) {
    if (first > last || last >= size || last - first + 1 != len) return false;
    if (r->kind == SUFFIX_RANGE)
        return last == size - 1 && first == (r->last < size ? size - r->last : 0);
    return first == r->first && last == (r->kind == CLOSED_RANGE && r->last < size ? r->last : size - 1);
}

static void download_headers(char extra[1200], const struct http *h, const char *path, const char *sha,
                             const char *range_head) {
    char encoded[3 * 255 + 1];
    const char *base = strrchr(path, '/');
    encode(encoded, base ? base + 1 : path, false);
    uint64_t generation;
    int head = snprintf(extra, 1200, "Content-Disposition: attachment; filename*=UTF-8''%s\r\n"
        "%s%s%s%s%s%s", encoded, sha ? "X-Content-SHA256: " : "", sha ? sha : "", sha ? "\r\n" : "",
        h->degraded && !strcmp(h->degraded, "1") ? "X-OKDisk-Degraded: 1\r\n" : "",
        h->unknown && !strcmp(h->unknown, "1") ? "X-OKDisk-Latest-Unknown: 1\r\n" : "", range_head);
    if (number(h->generation, UINT64_MAX, &generation))
        snprintf(extra + head, 1200 - (size_t)head, "X-OKDisk-Generation: %llu\r\n", (unsigned long long)generation);
}

/* The server has already verified and sliced its snapshot. Its whole-file
 * digest cannot verify this body. Stream exactly the validated slice length;
 * after sending headers, a failed read must leave an incomplete response. */
static void stream_range(int fd, int remote, const struct http *h, const char *path, const char *range_head,
                         uint64_t len, uint64_t end) {
    char extra[1200], buf[65536];
    download_headers(extra, h, path, NULL, range_head);
    size_t pending = h->used - h->consumed;
    if (!reply_head(fd, 206, "application/octet-stream", len, extra, end) ||
        !send_until(fd, h->data + h->consumed, pending, end)) return;
    for (len -= pending; len;) {
        size_t want = len < sizeof(buf) ? (size_t)len : sizeof(buf);
        ssize_t n = recv_until(remote, buf, want, end);
        if (n <= 0 || !send_until(fd, buf, (size_t)n, end)) return;
        len -= (size_t)n;
    }
}

static atomic_uint stages;

static void download(int fd, int remote, const struct http *h, const char *path, uint64_t len, uint64_t end) {
    if (!valid_sha(h->sha)) { PROBLEM(fd, 502, "verification_failed", "Upstream did not supply a valid SHA-256 digest"); return; }
    if (len > FILE_MAX) { PROBLEM(fd, 413, "file_too_large", "The local download limit is 1 GiB per file"); return; }
    if (atomic_fetch_add(&stages, 1) >= 2) {
        atomic_fetch_sub(&stages, 1);
        PROBLEM(fd, 503, "busy", "Two verified downloads are already in progress");
        return;
    }
    int tmp = stage_open();
    if (tmp < 0) { PROBLEM(fd, 507, "staging_failed", "Cannot open private download staging space"); goto done; }
    unsigned char digest[CC_SHA256_DIGEST_LENGTH];
    CC_SHA256_CTX sha;
    CC_SHA256_Init(&sha);
    char buf[65536];
    uint64_t n = h->used - h->consumed;
    if (n > len) goto framing;
    CC_SHA256_Update(&sha, h->data + h->consumed, (CC_LONG)n);
    if (!write_file(tmp, h->data + h->consumed, (size_t)n)) goto storage;
    while (n < len) {
        size_t want = len - n < sizeof(buf) ? (size_t)(len - n) : sizeof(buf);
        ssize_t got = recv_until(remote, buf, want, end);
        if (got <= 0) {
            if (got < 0 && errno == ETIMEDOUT) PROBLEM(fd, 504, "upstream_timeout", "File transfer timed out before verification");
            else PROBLEM(fd, 502, "verification_failed", "Upstream file was truncated or interrupted");
            goto close_tmp;
        }
        CC_SHA256_Update(&sha, buf, (CC_LONG)got);
        if (!write_file(tmp, buf, (size_t)got)) goto storage;
        n += (size_t)got;
    }
    CC_SHA256_Final(digest, &sha);
    char sha_hex[65];
    for (size_t i = 0; i < sizeof(digest); i++) snprintf(sha_hex + i * 2, 3, "%02x", (unsigned)digest[i]);
    if (strcasecmp(h->sha, sha_hex)) {
        PROBLEM(fd, 502, "verification_failed", "Upstream file failed SHA-256 verification");
        goto close_tmp;
    }
    if (lseek(tmp, 0, SEEK_SET) < 0) goto storage;
    char extra[1200];
    download_headers(extra, h, path, sha_hex, "");
    end = now_ms() + 300000;
    if (!reply_head(fd, 200, "application/octet-stream", len, extra, end)) goto close_tmp;
    while (len) {
        size_t want = len < sizeof(buf) ? (size_t)len : sizeof(buf);
        ssize_t got = read(tmp, buf, want);
        if (got < 0 && errno == EINTR) continue;
        if (got <= 0 || !send_until(fd, buf, (size_t)got, end)) break;
        len -= (size_t)got;
    }
    goto close_tmp;
framing:
    PROBLEM(fd, 502, "verification_failed", "Upstream sent bytes beyond its declared file length");
    goto close_tmp;
storage:
    PROBLEM(fd, 507, "staging_failed", "Could not write the verified download to temporary space");
close_tmp:
    close(tmp);
done:
    atomic_fetch_sub(&stages, 1);
}

static int upstream_status(const char *line) {
    size_t n = strlen(line);
    if (n < 12 || (strncmp(line, "HTTP/1.0 ", 9) && strncmp(line, "HTTP/1.1 ", 9)) ||
        (line[12] && line[12] != ' ')) return 0;
    char digits[4] = {line[9], line[10], line[11], '\0'};
    uint64_t status;
    return number(digits, 599, &status) ? (int)status : 0;
}

enum body_kind { NO_BODY, JSON_BODY, FILE_BODY };
struct proxy_request {
    const char *method, *route, *download, *json;
    const struct http *local;
    const struct byte_range *range;
    uint64_t len;
    enum body_kind body;
};

enum upload_result { UPLOAD_SENT, UPLOAD_EARLY, UPLOAD_INCOMPLETE, UPLOAD_CLIENT_TIMEOUT,
                     UPLOAD_REMOTE_TIMEOUT, UPLOAD_STOPPED };

/* Keep at most one block in flight in userspace. Readability upstream takes
 * precedence over both legs of the copy: a refused upload can reply before
 * consuming the body, including when the browser isn't sending more bytes. */
static enum upload_result stream_upload(int fd, int remote, const struct http *h, uint64_t len) {
    char buf[UPLOAD_BLOCK];
    const char *p = h->data + h->consumed;
    size_t pending = h->used - h->consumed;
    uint64_t end = now_ms() + UPLOAD_MAX_MS, idle = now_ms() + UPLOAD_IDLE_MS;
    while (len && !stopping) {
        uint64_t deadline = end < idle ? end : idle, now = now_ms();
        if (now >= deadline) return pending ? UPLOAD_REMOTE_TIMEOUT : UPLOAD_CLIENT_TIMEOUT;
        struct pollfd io[] = {{ .fd = pending ? -1 : fd, .events = POLLIN },
                              { .fd = remote, .events = POLLIN | (pending ? POLLOUT : 0) }};
        int ready = poll(io, 2, deadline - now > 200 ? 200 : (int)(deadline - now));
        if (ready == 0) {
            /* Detect a browser that disappeared while upstream is backpressured.
             * A half-close after the complete body has been read is valid. */
            if (pending && pending < len) {
                char byte;
                ssize_t n = recv(fd, &byte, 1, MSG_PEEK);
                if (n == 0 || (n < 0 && errno != EINTR && errno != EAGAIN && errno != EWOULDBLOCK))
                    return UPLOAD_INCOMPLETE;
            }
            continue;
        }
        if (ready < 0 && errno == EINTR) continue;
        if (ready < 0 || (io[1].revents & (POLLIN | POLLERR | POLLHUP | POLLNVAL))) return UPLOAD_EARLY;
        ssize_t n;
        if (pending) {
            if (!(io[1].revents & POLLOUT)) continue;
            n = send(remote, p, pending, 0);
            if (n > 0) { p += n; pending -= (size_t)n; len -= (size_t)n; }
        } else {
            if (!io[0].revents) continue;
            n = recv(fd, buf, len < sizeof(buf) ? (size_t)len : sizeof(buf), 0);
            if (n > 0) { p = buf; pending = (size_t)n; }
        }
        if (n > 0) idle = now_ms() + UPLOAD_IDLE_MS;
        else if (n == 0 || (errno != EINTR && errno != EAGAIN && errno != EWOULDBLOCK))
            return pending ? UPLOAD_EARLY : UPLOAD_INCOMPLETE;
    }
    return len ? UPLOAD_STOPPED : UPLOAD_SENT;
}

static void forward(int fd, const struct proxy_request *r) {
    struct endpoint ep = endpoint_get();
    if (!ep.port) { PROBLEM(fd, 503, "not_configured", "Configure the remote API endpoint in the client settings"); return; }
    int remote = connect_upstream(&ep);
    if (remote < 0) {
        if (errno == ETIMEDOUT) PROBLEM(fd, 504, "upstream_timeout", "The remote API connection timed out");
        else PROBLEM(fd, 502, "upstream_unavailable", "Cannot connect to the configured remote API");
        return;
    }
    char body_head[384] = "";
    if (r->body != NO_BODY) {
        const char *sha = r->body == FILE_BODY ? r->local->sha : NULL;
        const char *key = r->body == FILE_BODY ? r->local->key : NULL;
        snprintf(body_head, sizeof(body_head), "Content-Type: %s\r\nContent-Length: %llu\r\n%s%s%s%s%s%s",
            r->body == FILE_BODY ? "application/octet-stream" : "application/json", (unsigned long long)r->len,
            sha ? "X-Content-SHA256: " : "", sha ? sha : "", sha ? "\r\n" : "",
            key ? "Idempotency-Key: " : "", key ? key : "", key ? "\r\n" : "");
    }
    char range_head[96] = "";
    if (r->range) {
        unsigned long long first = r->range->first, last = r->range->last;
        switch (r->range->kind) {
        case CLOSED_RANGE: snprintf(range_head, sizeof(range_head), "Range: bytes=%llu-%llu\r\n", first, last); break;
        case OPEN_RANGE: snprintf(range_head, sizeof(range_head), "Range: bytes=%llu-\r\n", first); break;
        case SUFFIX_RANGE: snprintf(range_head, sizeof(range_head), "Range: bytes=-%llu\r\n", last); break;
        }
    }
    char request[3 * REMOTE_MAX + 768];
    bool ipv6 = ep.address.ss_family == AF_INET6;
    int n = snprintf(request, sizeof(request), "%s %s HTTP/1.1\r\nHost: %s%s%s:%u\r\n"
        "Accept: %s\r\nAccept-Encoding: identity\r\nCache-Control: no-cache\r\nConnection: close\r\n%s%s\r\n",
        r->method, r->route, ipv6 ? "[" : "", ep.ip, ipv6 ? "]" : "", ep.port,
        r->download ? "application/octet-stream, application/json" : "application/json", body_head, range_head);
    uint64_t end = now_ms() + (r->download ? 300000 : 90000);
    struct http h = {0};
    bool early = false;
    if (n <= 0 || (size_t)n >= sizeof(request) || !send_until(remote, request, (size_t)n, end)) goto bad;
    if (r->body == JSON_BODY && !send_until(remote, r->json, (size_t)r->len, end)) goto bad;
    if (r->body == FILE_BODY) {
        switch (stream_upload(fd, remote, r->local, r->len)) {
        case UPLOAD_EARLY: early = true; break;
        case UPLOAD_SENT: break;
        case UPLOAD_INCOMPLETE:
            close(remote);
            PROBLEM(fd, 400, "incomplete_body", "The upload ended before its declared length");
            return;
        case UPLOAD_CLIENT_TIMEOUT:
            close(remote);
            PROBLEM(fd, 408, "upload_timeout", "The local upload timed out before its declared length");
            return;
        case UPLOAD_REMOTE_TIMEOUT: goto timeout;
        case UPLOAD_STOPPED: goto done;
        }
        end = now_ms() + (early ? 30000 : 90000);
    }
    errno = 0;
    if (!read_head(remote, &h, end, true)) {
        if (errno == ETIMEDOUT) goto timeout;
        goto bad;
    }
    int status = upstream_status(h.line);
    uint64_t len;
    bool success = status == 200 || (status == 201 && !r->download && strcmp(r->method, "GET")) ||
        (status == 206 && r->range);
    if ((success ? early : status < 400 || status > 599) || h.transfer ||
        (h.encoding && strcasecmp(h.encoding, "identity")) || !number(h.length, UINT64_MAX, &len)) goto bad;
    if (status == 200 && r->download) {
        if (!media(h.type, "application/octet-stream") || (r->range && h.content_range)) goto bad;
        download(fd, remote, &h, r->download, len, end);
        goto done;
    }
    char extra[128] = "";
    if (status == 206) {
        uint64_t first, last, size;
        if (!media(h.type, "application/octet-stream") || !valid_sha(h.sha) ||
            !parse_content_range(&h, false, &first, &last, &size) ||
            !matches_range(r->range, first, last, size, len) || h.used - h.consumed > len) goto bad;
        if (size > FILE_MAX) {
            PROBLEM(fd, 413, "file_too_large", "The local download limit is 1 GiB per file");
            goto done;
        }
        snprintf(extra, sizeof(extra), "Accept-Ranges: bytes\r\nContent-Range: bytes %llu-%llu/%llu\r\n",
            (unsigned long long)first, (unsigned long long)last, (unsigned long long)size);
        stream_range(fd, remote, &h, r->download, extra, len, end);
        goto done;
    }
    if (status == 416 && r->range) {
        uint64_t size;
        if (!parse_content_range(&h, true, NULL, NULL, &size)) goto bad;
        snprintf(extra, sizeof(extra), "Accept-Ranges: bytes\r\nContent-Range: bytes */%llu\r\n", (unsigned long long)size);
    }
    if (!media(h.type, "application/json") || !len || len > JSON_MAX) goto bad;
    char *body = malloc((size_t)len);
    if (!body) { PROBLEM(fd, 503, "busy", "Cannot allocate response buffer"); goto done; }
    errno = 0;
    if (!read_body(remote, &h, body, (size_t)len, end)) {
        free(body);
        if (errno == ETIMEDOUT) goto timeout;
        goto bad;
    }
    uint64_t retry;
    if ((status == 429 || status == 503) && number(h.retry, UINT32_MAX, &retry))
        snprintf(extra, sizeof(extra), "Retry-After: %llu\r\n", (unsigned long long)retry);
    reply(fd, status, TYPE_JSON, body, (size_t)len, extra);
    free(body);
    goto done;
timeout:
    PROBLEM(fd, 504, "upstream_timeout", "The remote API transfer timed out");
    goto done;
bad:
    PROBLEM(fd, 502, "bad_upstream_response", "The remote API connection was lost or returned an unsupported response");
done:
    close(remote);
}

static bool token_matches(const char *token) {
    if (!token || strlen(token) != sizeof(mutation_token) - 1) return false;
    unsigned diff = 0;
    for (size_t i = 0; i < sizeof(mutation_token) - 1; i++) diff |= (unsigned char)token[i] ^ (unsigned char)mutation_token[i];
    return diff == 0;
}

static bool valid_key(const char *key) {
    const char *alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789";
    const char *allowed = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._:-";
    size_t n = strlen(key);
    return n > 0 && n <= 128 && strchr(alnum, key[0]) && strspn(key, allowed) == n;
}

/* Keep the file transfer workers bounded independently of short UI requests. */
static atomic_uint uploads;

static void public_api(int fd, char *target, const struct http *h, const char *method, uint64_t len, uint64_t end) {
    char *query = strchr(target, '?');
    if (query) *query++ = '\0';
    char route[3 * REMOTE_MAX + 80], path[REMOTE_MAX + 3], encoded[3 * REMOTE_MAX + 1];
    bool get = !strcmp(method, "GET"), post = !strcmp(method, "POST"), patch = !strcmp(method, "PATCH"),
        put = !strcmp(method, "PUT"), del = !strcmp(method, "DELETE");
    const char *file = NULL;
    enum body_kind body = NO_BODY;
    if (!strcmp(target, "/v1/health")) {
        if (!get) { method_error(fd, "GET"); return; }
        strlcpy(route, target, sizeof(route));
    } else if (!strcmp(target, "/v1/dirs") || !strcmp(target, "/v1/dirs/")) {
        if (!get && !post) { method_error(fd, "GET, POST"); return; }
        if (post) body = JSON_BODY;
        strlcpy(route, "/v1/dirs", sizeof(route));
    } else if (!strncmp(target, "/v1/dirs/", 9)) {
        char *dir = target + 9;
        char *suffix = strchr(dir, '/');
        if (suffix) *suffix++ = '\0';
        if (suffix && strcmp(suffix, "browse") && strcmp(suffix, "folders") && strcmp(suffix, "files") &&
            strncmp(suffix, "files/", 6)) goto no_route;
        if (!dir_id(dir)) { PROBLEM(fd, 400, "invalid_directory", "Directory ID must be 32 lowercase hex characters"); return; }
        if (!suffix) {
            if (!patch && !del) { method_error(fd, "PATCH, DELETE"); return; }
            if (patch) body = JSON_BODY;
            snprintf(route, sizeof(route), "/v1/dirs/%s", dir);
        } else if (!strcmp(suffix, "browse")) {
            if (!get) { method_error(fd, "GET"); return; }
            path[0] = '\0';
            if (query && *query && (strncmp(query, "path=", 5) || strchr(query, '&') ||
                !decode(path, sizeof(path), query + 5, true, false))) goto bad_query;
            if (!remote_path(path, true)) goto bad_path;
            encode(encoded, path, false);
            snprintf(route, sizeof(route), "/v1/dirs/%s/browse?path=%s", dir, encoded);
            query = NULL;
        } else if (!strcmp(suffix, "folders")) {
            if (!post && !patch && !del) { method_error(fd, "POST, PATCH, DELETE"); return; }
            body = JSON_BODY;
            snprintf(route, sizeof(route), "/v1/dirs/%s/folders", dir);
        } else if (!strcmp(suffix, "files") || !strcmp(suffix, "files/")) {
            if (!get) { method_error(fd, "GET"); return; }
            snprintf(route, sizeof(route), "/v1/dirs/%s/files", dir);
        } else {
            if (!get && !put && !del) { method_error(fd, "GET, PUT, DELETE"); return; }
            if (!decode(path, sizeof(path), suffix + 6, false, true) || !remote_path(path, false)) goto bad_path;
            encode(encoded, path, true);
            snprintf(route, sizeof(route), "/v1/dirs/%s/files/%s", dir, encoded);
            if (get) file = path;
            if (put) body = FILE_BODY;
        }
    } else goto no_route;
    if (query && *query) goto bad_query;
    if (!get && (!h->origin || !token_matches(h->token))) {
        PROBLEM(fd, 403, "mutation_not_allowed", "File changes require a same-origin UI token"); return;
    }
    if (h->used - h->consumed > len || (body == NO_BODY && len)) {
        PROBLEM(fd, 400, "unexpected_body", "The request body does not match the declared content length or route"); return;
    }
    struct proxy_request req = { .method = method, .route = route, .download = file, .local = h, .len = len, .body = body };
    struct byte_range range = {0};
    if (file && h->range && !h->multiple_ranges && !h->if_range && !h->hop_range &&
        !strncasecmp(h->range, "bytes=", 6) && !strchr(h->range + 6, ',')) {
        if (!parse_range(h->range + 6, &range)) {
            PROBLEM(fd, 400, "invalid_range", "Use a single byte range with unsigned 64-bit offsets");
            return;
        }
        req.range = &range;
    }
    if (body == NO_BODY) forward(fd, &req);
    else if (!h->length) PROBLEM(fd, 411, "length_required", "Send a Content-Length header");
    else if (body == JSON_BODY) {
        if (!media(h->type, "application/json")) { PROBLEM(fd, 415, "unsupported_media_type", "Use application/json"); return; }
        if (len > JSON_REQUEST_MAX) { PROBLEM(fd, 413, "too_large", "The local JSON request limit is 64 KiB"); return; }
        char json[JSON_REQUEST_MAX];
        if (!len || !read_body(fd, h, json, (size_t)len, end)) {
            PROBLEM(fd, 400, "invalid_body", "The JSON body is missing or incomplete"); return;
        }
        req.json = json;
        forward(fd, &req);
    } else {
        if (!media(h->type, "application/octet-stream")) { PROBLEM(fd, 415, "unsupported_media_type", "Use application/octet-stream"); return; }
        if (len > FILE_MAX) { PROBLEM(fd, 413, "too_large", "The local upload limit is 1 GiB per file"); return; }
        if ((h->sha && !valid_sha(h->sha)) || (h->key && !valid_key(h->key))) {
            PROBLEM(fd, 400, "invalid_argument", "Invalid upload digest or idempotency key"); return;
        }
        if (atomic_fetch_add(&uploads, 1) < 2) forward(fd, &req);
        else PROBLEM(fd, 503, "busy", "Two uploads are already in progress");
        atomic_fetch_sub(&uploads, 1);
    }
    return;
no_route:
    PROBLEM(fd, 404, "not_found", "No such public file API route");
    return;
bad_query:
    PROBLEM(fd, 400, "invalid_query", "Only a single path parameter is accepted for browse");
    return;
bad_path:
    PROBLEM(fd, 400, "invalid_path", "Invalid remote path");
}

struct field { const char *name; char *dest; size_t cap; bool seen; };
static bool form_fields(char *s, struct field *fields, size_t n, size_t required) {
    while (s) {
        char *next = strchr(s, '&');
        if (next) *next++ = '\0';
        char *eq = strchr(s, '=');
        if (!eq) return false;
        *eq++ = '\0';
        size_t i = 0;
        while (i < n && strcmp(s, fields[i].name)) ++i;
        if (i == n || fields[i].seen || !decode(fields[i].dest, fields[i].cap, eq, true, false)) return false;
        fields[i].seen = true;
        s = next;
    }
    for (size_t i = 0; i < required; i++) if (!fields[i].seen) return false;
    return true;
}

static bool form(char *s, struct field *fields, size_t n) {
    return form_fields(s, fields, n, n);
}

static void ui_json(int fd, bool config) {
    char *buf = NULL;
    size_t len = 0;
    FILE *f = open_memstream(&buf, &len);
    if (!f) { PROBLEM(fd, 503, "busy", "Cannot allocate response buffer"); return; }
    if (config) {
        struct endpoint ep = endpoint_get();
        fputs("{\"host\":", f); json_string(f, ep.ip);
        fprintf(f, ",\"port\":%u,\"token\":\"%s\"}\n", ep.port, mutation_token);
    } else mounts_json(f);
    if (fclose(f) == 0) reply(fd, 200, TYPE_JSON, buf, len, "");
    free(buf);
}

static void ui_post(int fd, const char *target, const struct http *h, uint64_t len, uint64_t end) {
    if (!h->origin || !token_matches(h->token)) {
        PROBLEM(fd, 403, "mutation_not_allowed", "Local setup and mount changes require a same-origin UI token"); return;
    }
    if (!media(h->type, TYPE_FORM)) { PROBLEM(fd, 415, "unsupported_media_type", "Use URL-encoded form data"); return; }
    if (!len || len > FORM_MAX) { PROBLEM(fd, 400, "invalid_form", "Missing or oversized form body"); return; }
    char body[FORM_MAX + 1];
    if (!read_body(fd, h, body, (size_t)len, end) || memchr(body, 0, (size_t)len)) {
        PROBLEM(fd, 400, "invalid_form", "Invalid form body"); return;
    }
    body[len] = '\0';
    if (!strcmp(target, "/ui/config")) {
        char host[INET6_ADDRSTRLEN], port[8];
        struct field fields[] = {{"host", host, sizeof(host), false}, {"port", port, sizeof(port), false}};
        struct endpoint ep;
        if (!form(body, fields, 2) || !endpoint_parse(&ep, host, port)) {
            PROBLEM(fd, 400, "invalid_endpoint", "Use localhost or a numeric unicast IPv4/IPv6 address and port 1–65535, not this client"); return;
        }
        if (!endpoint_save(&ep)) { PROBLEM(fd, 500, "state_write_failed", "Could not save the remote API endpoint"); return; }
        ui_json(fd, true);
        return;
    }
    unsigned id = 0;
    int status;
    const char *error = "Mount action failed";
    bool start = !strcmp(target, "/ui/mounts");
    if (start) {
        char dir[DIR_LEN + 1], path[REMOTE_MAX + 3], name[REMOTE_MAX + 1] = {0};
        struct field fields[] = {{"dir", dir, sizeof(dir), false}, {"path", path, sizeof(path), false},
                                 {"name", name, sizeof(name), false}};
        if (!form_fields(body, fields, 3, 2) || !dir_id(dir) || !remote_path(path, true) || !valid_utf8(name)) {
            PROBLEM(fd, 400, "invalid_form", "An OKDisk directory ID and valid remote folder path are required"); return;
        }
        struct endpoint ep = endpoint_get();
        status = mount_start(&ep, dir, path, name, &id, &error);
    } else {
        char text[16];
        uint64_t number_id;
        struct field field = {"id", text, sizeof(text), false};
        if (!form(body, &field, 1) || !number(text, UINT_MAX, &number_id) || !number_id) {
            PROBLEM(fd, 400, "invalid_form", "A valid managed mount ID is required"); return;
        }
        id = (unsigned)number_id;
        status = mount_stop(id, &error);
    }
    if (status >= 400) { PROBLEM(fd, status, "mount_action_failed", error); return; }
    char result[100];
    int n = snprintf(result, sizeof(result), "{\"id\":%u,\"status\":\"%s\"}\n", id,
                     start ? "starting" : status == 200 ? "stopped" : "stopping");
    reply(fd, status, TYPE_JSON, result, (size_t)n, "");
}

void serve(int fd) {
    uint64_t end = now_ms() + 5000;
    struct http h = {0};
    if (!read_head(fd, &h, end, false)) { PROBLEM(fd, 400, "invalid_http", "Missing, malformed or oversized HTTP header"); return; }
    char loopback[32], localhost[32], origin[48];
    snprintf(loopback, sizeof(loopback), "127.0.0.1:%u", local_port);
    snprintf(localhost, sizeof(localhost), "localhost:%u", local_port);
    const char *canonical;
    if (h.host && (!strcmp(h.host, loopback) || (local_port == 80 && !strcmp(h.host, "127.0.0.1"))))
        canonical = local_port == 80 ? "127.0.0.1" : loopback;
    else if (h.host && (!strcasecmp(h.host, localhost) || (local_port == 80 && !strcasecmp(h.host, "localhost"))))
        canonical = local_port == 80 ? "localhost" : localhost;
    else { PROBLEM(fd, 421, "bad_host", "Host must match the loopback listener and port"); return; }
    snprintf(origin, sizeof(origin), "http://%s", canonical);
    if ((h.origin && strcmp(h.origin, origin)) ||
        (h.fetch_site && strcmp(h.fetch_site, "same-origin") && strcmp(h.fetch_site, "none"))) {
        PROBLEM(fd, 403, "origin_not_allowed", "Cross-origin requests are not allowed"); return;
    }
    char *method = h.line;
    char *target = strchr(method, ' ');
    if (!target) goto bad;
    *target++ = '\0';
    char *version = strchr(target, ' ');
    if (!version) goto bad;
    *version++ = '\0';
    if (!field_name(method) || (strcmp(version, "HTTP/1.1") && strcmp(version, "HTTP/1.0")) ||
        target[0] != '/' || target[1] == '/' || strchr(target, '#') || strchr(target, '\\') || strchr(target, '\t')) goto bad;
    uint64_t len = 0;
    if (h.transfer || h.encoding || (h.length && !number(h.length, UINT64_MAX, &len))) goto bad;
    if (h.expect) { PROBLEM(fd, 417, "unexpected_expect", "Expect is not supported"); return; }
    if (!strcmp(method, "GET") && (len || h.used != h.consumed)) goto bad;
    if (!strncmp(target, "/v1/", 4)) { public_api(fd, target, &h, method, len, end); return; }
    if (!strcmp(target, "/ui/config") || !strcmp(target, "/ui/mounts") || !strcmp(target, "/ui/unmount")) {
        bool unmount = !strcmp(target, "/ui/unmount");
        if (!strcmp(method, "GET") && !unmount) ui_json(fd, !strcmp(target, "/ui/config"));
        else if (!strcmp(method, "POST")) ui_post(fd, target, &h, len, end);
        else method_error(fd, unmount ? "POST" : "GET, POST");
        return;
    }
    const unsigned char *asset;
    size_t size;
    const char *type;
    if (!strcmp(target, "/")) { asset = web_html; size = sizeof(web_html); type = "text/html; charset=utf-8"; }
    else if (!strcmp(target, "/app.js")) { asset = web_js; size = sizeof(web_js); type = "text/javascript; charset=utf-8"; }
    else if (!strcmp(target, "/style.css")) { asset = web_css; size = sizeof(web_css); type = "text/css; charset=utf-8"; }
    else { PROBLEM(fd, 404, "not_found", "No such local route"); return; }
    if (strcmp(method, "GET")) method_error(fd, "GET");
    else reply(fd, 200, type, asset, size, "");
    return;
bad:
    PROBLEM(fd, 400, "invalid_http", "Unexpected body, request format or transfer encoding");
}
