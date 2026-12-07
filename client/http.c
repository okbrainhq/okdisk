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
#define HEAD_MAX (16 * 1024)
#define FORM_MAX (8 * 1024)
#define TYPE_JSON "application/json; charset=utf-8"
#define TYPE_FORM "application/x-www-form-urlencoded"

struct http {
    char data[HEAD_MAX + 1];
    size_t used, consumed;
    char *line, *host, *origin, *fetch_site, *token, *length, *type, *transfer, *encoding,
        *expect, *sha, *generation, *degraded, *unknown, *retry;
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

static bool field_name(const char *s) {
    const char *allowed = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!#$%&'*+-.^_`|~";
    return *s && strspn(s, allowed) == strlen(s);
}

static bool header_ascii(const char *s) {
    for (; *s; ++s) if (*s != '\t' && ((unsigned char)*s < 32 || (unsigned char)*s > 126)) return false;
    return true;
}

/* A single bounded, strictly framed message. No folded headers, chunking or
 * keep-alive. The first body bytes, if read with the header, remain in h->data. */
static bool read_head(int fd, struct http *h, uint64_t end) {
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
        {"X-Content-SHA256", &h->sha}, {"X-OKDisk-Generation", &h->generation},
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
    case 202: return "Accepted";
    case 400: return "Bad Request";
    case 403: return "Forbidden";
    case 404: return "Not Found";
    case 405: return "Method Not Allowed";
    case 409: return "Conflict";
    case 413: return "Content Too Large";
    case 415: return "Unsupported Media Type";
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
    if (reply_head(fd, status, type, len, extra, end)) (void)send_until(fd, body, len, end);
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
    char h[24];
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
    char encoded[3 * 255 + 1], extra[1200];
    const char *base = strrchr(path, '/');
    encode(encoded, base ? base + 1 : path, false);
    uint64_t generation;
    int head = snprintf(extra, sizeof(extra), "Content-Disposition: attachment; filename*=UTF-8''%s\r\n"
        "X-Content-SHA256: %s\r\n%s%s", encoded, sha_hex,
        h->degraded && !strcmp(h->degraded, "1") ? "X-OKDisk-Degraded: 1\r\n" : "",
        h->unknown && !strcmp(h->unknown, "1") ? "X-OKDisk-Latest-Unknown: 1\r\n" : "");
    if (number(h->generation, UINT64_MAX, &generation))
        snprintf(extra + head, sizeof(extra) - (size_t)head, "X-OKDisk-Generation: %llu\r\n", (unsigned long long)generation);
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

static void forward(int fd, const char *route, const char *file) {
    struct endpoint ep = endpoint_get();
    if (!ep.port) { PROBLEM(fd, 503, "not_configured", "Configure the remote API endpoint in the client settings"); return; }
    int remote = connect_upstream(&ep);
    if (remote < 0) {
        if (errno == ETIMEDOUT) PROBLEM(fd, 504, "upstream_timeout", "The remote API connection timed out");
        else PROBLEM(fd, 502, "upstream_unavailable", "Cannot connect to the configured remote API");
        return;
    }
    char request[3 * REMOTE_MAX + 512];
    bool ipv6 = ep.address.ss_family == AF_INET6;
    int n = snprintf(request, sizeof(request), "GET %s HTTP/1.1\r\nHost: %s%s%s:%u\r\n"
        "Accept: %s\r\nAccept-Encoding: identity\r\nCache-Control: no-cache\r\nConnection: close\r\n\r\n",
        route, ipv6 ? "[" : "", ep.ip, ipv6 ? "]" : "", ep.port,
        file ? "application/octet-stream, application/json" : "application/json");
    uint64_t end = now_ms() + (file ? 300000 : 90000);
    struct http h = {0};
    if (n <= 0 || (size_t)n >= sizeof(request) || !send_until(remote, request, (size_t)n, end)) goto bad;
    errno = 0;
    if (!read_head(remote, &h, end)) {
        if (errno == ETIMEDOUT) goto timeout;
        goto bad;
    }
    int status = upstream_status(h.line);
    uint64_t len;
    if ((status != 200 && (status < 400 || status > 599)) || h.transfer ||
        (h.encoding && strcasecmp(h.encoding, "identity")) || !number(h.length, UINT64_MAX, &len)) goto bad;
    if (status == 200 && file) {
        if (!media(h.type, "application/octet-stream")) goto bad;
        download(fd, remote, &h, file, len, end);
        goto done;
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
    char extra[64] = "";
    uint64_t retry;
    if (status == 503 && number(h.retry, UINT32_MAX, &retry))
        snprintf(extra, sizeof(extra), "Retry-After: %llu\r\n", (unsigned long long)retry);
    reply(fd, status, TYPE_JSON, body, (size_t)len, extra);
    free(body);
    goto done;
timeout:
    PROBLEM(fd, 504, "upstream_timeout", "The remote API response timed out");
    goto done;
bad:
    PROBLEM(fd, 502, "bad_upstream_response", "The remote API returned an invalid or unsupported response");
done:
    close(remote);
}

static void read_api(int fd, char *target, const char *method) {
    char *query = strchr(target, '?');
    if (query) *query++ = '\0';
    char route[3 * REMOTE_MAX + 80], path[REMOTE_MAX + 3], encoded[3 * REMOTE_MAX + 1];
    const char *file = NULL;
    if (!strcmp(target, "/v1/health") || !strcmp(target, "/v1/dirs") || !strcmp(target, "/v1/dirs/"))
        strlcpy(route, target, sizeof(route));
    else if (!strncmp(target, "/v1/dirs/", 9)) {
        char *dir = target + 9;
        char *suffix = strchr(dir, '/');
        if (!suffix) goto no_route;
        *suffix++ = '\0';
        bool browse = !strcmp(suffix, "browse");
        bool listing = !strcmp(suffix, "files");
        bool is_file = !strncmp(suffix, "files/", 6);
        if (!browse && !listing && !is_file) goto no_route;
        if (strcmp(method, "GET")) { method_error(fd, "GET"); return; }
        if (!dir_id(dir)) { PROBLEM(fd, 400, "invalid_directory", "Directory ID must be 32 lowercase hex characters"); return; }
        if (browse) {
            path[0] = '\0';
            if (query && *query && (strncmp(query, "path=", 5) || strchr(query, '&') ||
                !decode(path, sizeof(path), query + 5, true, false))) goto bad_query;
            if (!remote_path(path, true)) goto bad_path;
            encode(encoded, path, false);
            snprintf(route, sizeof(route), "/v1/dirs/%s/browse?path=%s", dir, encoded);
            query = NULL;
        } else if (listing) snprintf(route, sizeof(route), "/v1/dirs/%s/files", dir);
        else {
            if (!decode(path, sizeof(path), suffix + 6, false, true) || !remote_path(path, false)) goto bad_path;
            encode(encoded, path, true);
            snprintf(route, sizeof(route), "/v1/dirs/%s/files/%s", dir, encoded);
            file = path;
        }
    } else goto no_route;
    if (strcmp(method, "GET")) { method_error(fd, "GET"); return; }
    if (query && *query) goto bad_query;
    forward(fd, route, file);
    return;
no_route:
    PROBLEM(fd, 404, "not_found", "No such read-only API route");
    return;
bad_query:
    PROBLEM(fd, 400, "invalid_query", "Only a single path parameter is accepted for browse");
    return;
bad_path:
    PROBLEM(fd, 400, "invalid_path", "Invalid remote path");
}

struct field { const char *name; char *dest; size_t cap; bool seen; };
static bool form(char *s, struct field *fields, size_t n) {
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
    for (size_t i = 0; i < n; i++) if (!fields[i].seen) return false;
    return true;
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

static bool token_matches(const char *token) {
    if (!token || strlen(token) != sizeof(mutation_token) - 1) return false;
    unsigned diff = 0;
    for (size_t i = 0; i < sizeof(mutation_token) - 1; i++) diff |= (unsigned char)token[i] ^ (unsigned char)mutation_token[i];
    return diff == 0;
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
        char dir[DIR_LEN + 1], path[REMOTE_MAX + 3], point[PATH_MAX];
        struct field fields[] = {{"dir", dir, sizeof(dir), false}, {"path", path, sizeof(path), false},
                                 {"mountpoint", point, sizeof(point), false}};
        if (!form(body, fields, 3) || !dir_id(dir) || !remote_path(path, true)) {
            PROBLEM(fd, 400, "invalid_form", "An OKDisk directory ID and valid remote folder path are required"); return;
        }
        struct endpoint ep = endpoint_get();
        status = mount_start(&ep, dir, path, point, &id, &error);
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
    if (!read_head(fd, &h, end)) { PROBLEM(fd, 400, "invalid_http", "Missing, malformed or oversized HTTP header"); return; }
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
    if (!strncmp(target, "/v1/", 4)) { read_api(fd, target, method); return; }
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
