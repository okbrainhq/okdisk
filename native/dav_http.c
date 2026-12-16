/* dav_http.c - WebDAV path decoding and HTTP helpers of the native share, after
 * linux/dav/path.go (decodeTarget, decodeDAVURI, encodeDAVHref, dates, parseMtime, ETag lists,
 * contentTypeForName). See dav_util.h. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "dav_util.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <time.h>

/* The mount of the request being served on this thread (du_set_mount): "/dav" on the admin
 * port of a fixture, "" on the network share (its "/" is the share root, as the Go share). */
static _Thread_local const char *tl_mount;

void du_set_mount(const char *mount) { tl_mount = mount; }
const char *du_mount(void) { return tl_mount ? tl_mount : "/dav"; }

static int hexv(int c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

static int raw_pchar(unsigned char c) {
    if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c >= 128) return 1;
    return c && strchr("-._~!$&'()*+,;=:@", c) != NULL;
}

int du_decode_target(const char *src, char *out, size_t cap, int *trailing) {
    *trailing = 0;
    size_t n = strlen(src);
    if (n > DU_TARGET_LIMIT) return 414;
    if (cap < 2) return 414;
    if (n == 0) {
        strcpy(out, "/");
        return 0;
    }
    if (src[0] != '/') return 400;
    const char *q = strchr(src, '?');
    size_t pn = q ? (size_t)(q - src) : n;
    if (q) {
        for (const char *s = q; *s; s++) {
            unsigned char c = (unsigned char)*s;
            if (c == '%') {
                if (!s[1] || !s[2] || hexv(s[1]) < 0 || hexv(s[2]) < 0) return 400;
                s += 2;
            } else if (!raw_pchar(c) && c != '?' && c != '/') {
                return 400;
            }
        }
    }
    *trailing = pn > 1 && src[pn - 1] == '/';
    size_t o = 0;
    out[o++] = '/';
    char seg[DU_MAX_SEGMENT + 2];
    size_t sl = 0;
    int seg_over = 0;
    for (size_t i = 1; i <= pn; i++) {
        if (i == pn || src[i] == '/') {
            if (i == pn && (*trailing || pn == 1)) break;
            if (seg_over || !du_valid_segment(seg, sl)) return 400;
            if (o + sl + 2 > cap || o + sl > DU_TARGET_LIMIT) return 414;
            memcpy(out + o, seg, sl);
            o += sl;
            if (i + 1 < pn) out[o++] = '/';
            sl = 0;
            continue;
        }
        unsigned char c = (unsigned char)src[i];
        if (c == '%') {
            if (i + 2 >= pn) return 400;
            int h = hexv(src[i + 1]), l = hexv(src[i + 2]);
            if (h < 0 || l < 0) return 400;
            c = (unsigned char)(h * 16 + l);
            i += 2;
        } else if (!raw_pchar(c)) {
            return 400;
        }
        if (sl > DU_MAX_SEGMENT) seg_over = 1;
        else seg[sl++] = (char)c;
    }
    out[o] = 0;
    if (o > DU_TARGET_LIMIT) return 414;
    return 0;
}

typedef struct {
    char host[256];
    int v6;
    unsigned char addr6[40]; /* normalised text of a numeric IPv6 host */
    unsigned port;
} authority;

/* parseAuthority (a subset good for loopback numeric hosts and names). */
static int parse_authority(const char *s, unsigned defport, authority *a) {
    while (*s == ' ' || *s == '\t') s++;
    size_t n = strlen(s);
    while (n && (s[n - 1] == ' ' || s[n - 1] == '\t')) n--;
    if (!n) return -1;
    memset(a, 0, sizeof *a);
    a->port = defport;
    const char *rest;
    size_t rn;
    if (s[0] == '[') {
        const char *end = memchr(s, ']', n);
        if (!end || (size_t)(end - s - 1) >= sizeof a->addr6) return -1;
        size_t k = (size_t)(end - s - 1);
        for (size_t i = 0; i < k; i++) {
            char c = s[1 + i];
            if (!(hexv(c) >= 0 || c == ':' || c == '.')) return -1;
            a->addr6[i] = (unsigned char)((c >= 'A' && c <= 'F') ? c + 32 : c);
        }
        if (!k) return -1;
        a->v6 = 1;
        rest = end + 1;
        rn = n - (size_t)(rest - s);
    } else {
        const char *colon = memchr(s, ':', n);
        size_t hn = colon ? (size_t)(colon - s) : n;
        if (!hn || hn >= sizeof a->host) return -1;
        for (size_t i = 0; i < hn; i++) {
            char c = s[i];
            if (!((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.' ||
                  c == '_'))
                return -1;
        }
        memcpy(a->host, s, hn);
        rest = s + hn;
        rn = n - hn;
    }
    if (!rn) return 0;
    if (rest[0] != ':' || rn == 1 || rn > 6) return -1;
    unsigned port = 0;
    for (size_t i = 1; i < rn; i++) {
        if (rest[i] < '0' || rest[i] > '9') return -1;
        port = port * 10 + (unsigned)(rest[i] - '0');
    }
    if (port == 0 || port > 65535) return -1;
    a->port = port;
    return 0;
}

static int same_origin(const authority *x, const authority *y) {
    if (x->port != y->port || x->v6 != y->v6) return 0;
    if (x->v6) return !strcmp((const char *)x->addr6, (const char *)y->addr6);
    return !strcasecmp(x->host, y->host);
}

/* Strip the mount from an origin-form target: the rest, or NULL when outside the mount. */
static const char *below_mount(const char *t) {
    const char *mount = du_mount();
    size_t m = strlen(mount);
    if (strncmp(t, mount, m)) return NULL;
    if (t[m] && t[m] != '/' && t[m] != '?') return NULL;
    return t + m;
}

int du_decode_uri(const char *host, const char *uri, char *out, size_t cap, int *trailing) {
    *trailing = 0;
    if (!uri || !*uri) return 400;
    if (strlen(uri) > DU_TARGET_LIMIT) return 414;
    if (uri[0] == '/') {
        const char *rest = below_mount(uri);
        if (!rest) return 502;
        return du_decode_target(rest, out, cap, trailing);
    }
    int tls;
    const char *after;
    if (!strncasecmp(uri, "http://", 7)) { tls = 0; after = uri + 7; }
    else if (!strncasecmp(uri, "https://", 8)) { tls = 1; after = uri + 8; }
    else return 400;
    size_t an = strcspn(after, "/?#");
    const char *tail = after + an;
    if (*tail == '#') return 400;
    char auth[512];
    if (an >= sizeof auth) return 400;
    memcpy(auth, after, an);
    auth[an] = 0;
    authority sup, loc;
    if (parse_authority(auth, tls ? 443 : 80, &sup) || !host || parse_authority(host, 80, &loc)) return 400;
    if (tls || !same_origin(&sup, &loc)) return 502;
    char path[DU_TARGET_LIMIT + 2];
    if (!*tail || *tail == '?') {
        if (snprintf(path, sizeof path, "/%s", tail) >= (int)sizeof path) return 414;
    } else {
        snprintf(path, sizeof path, "%s", tail);
    }
    const char *rest = below_mount(path);
    if (!rest) return 502;
    return du_decode_target(rest, out, cap, trailing);
}

void du_dav_split(const char *path, char *top, size_t tcap, const char **rel) {
    if (tcap) top[0] = 0;
    *rel = "";
    if (!path || !strcmp(path, "/") || !*path) return;
    const char *s = path + (path[0] == '/');
    const char *slash = strchr(s, '/');
    size_t n = slash ? (size_t)(slash - s) : strlen(s);
    if (n >= tcap) n = tcap ? tcap - 1 : 0;
    memcpy(top, s, n);
    top[n] = 0;
    if (slash) *rel = slash + 1;
}

int du_path_within(const char *p, const char *root) {
    if (!strcmp(root, "/")) return p[0] == '/';
    size_t n = strlen(root);
    return !strcmp(p, root) || (strlen(p) > n && !strncmp(p, root, n) && p[n] == '/');
}

int du_dav_parent(const char *p, char *out, size_t cap) {
    if (!p || !*p || !strcmp(p, "/")) return -1;
    const char *slash = strrchr(p, '/');
    size_t n = slash && slash > p ? (size_t)(slash - p) : 1;
    if (n >= cap) return -1;
    memcpy(out, p, n);
    out[n] = 0;
    return 0;
}

void db_dav_href(dbuf *b, const char *path, int collection) {
    db_puts(b, du_mount());
    db_href(b, path);
    if (collection && strcmp(path, "/")) db_puts(b, "/");
}

void db_xml_go(dbuf *b, const char *s, int attr) {
    for (; *s; s++) {
        switch (*s) {
        case '&': db_puts(b, "&amp;"); break;
        case '<': db_puts(b, "&lt;"); break;
        case '>': db_puts(b, "&gt;"); break;
        case '"': db_puts(b, attr ? "&quot;" : "\""); break;
        case '\r': db_puts(b, "&#13;"); break;
        case '\n': db_puts(b, attr ? "&#10;" : "\n"); break;
        case '\t': db_puts(b, attr ? "&#9;" : "\t"); break;
        default: db_put(b, s, 1);
        }
    }
}

/* ---------------- dates ---------------- */

static const char *const WD[7] = {"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"};
static const char *const MON[12] = {"Jan", "Feb", "Mar", "Apr", "May", "Jun",
                                    "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"};

static int civil(int64_t sec, struct tm *tm) {
    if (sec < 0) return -1;
    time_t t = (time_t)sec;
    if ((int64_t)t != sec || !gmtime_r(&t, tm)) return -1;
    int y = tm->tm_year + 1900;
    return y < 1601 || y > 9999 ? -1 : 0;
}

void du_http_date(int64_t sec, char out[40]) {
    struct tm tm;
    out[0] = 0;
    if (civil(sec, &tm)) return;
    snprintf(out, 40, "%s, %02d %s %04d %02d:%02d:%02d GMT", WD[tm.tm_wday], tm.tm_mday, MON[tm.tm_mon],
             tm.tm_year + 1900, tm.tm_hour, tm.tm_min, tm.tm_sec);
}

void du_iso_date(int64_t sec, char out[40]) {
    struct tm tm;
    out[0] = 0;
    if (civil(sec, &tm)) return;
    snprintf(out, 40, "%04d-%02d-%02dT%02d:%02d:%02dZ", tm.tm_year + 1900, tm.tm_mon + 1, tm.tm_mday, tm.tm_hour,
             tm.tm_min, tm.tm_sec);
}

static int fixed_uint(const char *s, size_t n, int *v) {
    int x = 0;
    if (!n) return -1;
    for (size_t i = 0; i < n; i++) {
        if (s[i] < '0' || s[i] > '9') return -1;
        x = x * 10 + (s[i] - '0');
    }
    *v = x;
    return 0;
}

static int leap(int y) { return y % 4 == 0 && (y % 100 != 0 || y % 400 == 0); }

/* days from 1970-01-01 to y-m-d (proleptic Gregorian) */
static int64_t days_from_civil(int y, int m, int d) {
    y -= m <= 2;
    int64_t era = (y >= 0 ? y : y - 399) / 400;
    int64_t yoe = y - era * 400;
    int64_t doy = (153 * (m + (m > 2 ? -3 : 9)) + 2) / 5 + d - 1;
    int64_t doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    return era * 146097 + doe - 719468;
}

int du_parse_imf(const char *in, int allow_offset, int64_t *out) {
    while (*in == ' ' || *in == '\t') in++;
    size_t n = strlen(in);
    while (n && (in[n - 1] == ' ' || in[n - 1] == '\t')) n--;
    const char *s = in;
    if (n != 29 && (!allow_offset || n != 31)) return -1;
    if (memcmp(s + 3, ", ", 2) || s[7] != ' ' || s[11] != ' ' || s[16] != ' ' || s[19] != ':' || s[22] != ':' ||
        s[25] != ' ')
        return -1;
    int day, year, hour, minute, second;
    if (fixed_uint(s + 5, 2, &day) || fixed_uint(s + 12, 4, &year) || fixed_uint(s + 17, 2, &hour) ||
        fixed_uint(s + 20, 2, &minute) || fixed_uint(s + 23, 2, &second))
        return -1;
    int mon = -1;
    for (int i = 0; i < 12; i++)
        if (!memcmp(s + 8, MON[i], 3)) mon = i;
    if (mon < 0 || year < 1969 || year > 2106) return -1;
    static const int md[12] = {31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31};
    int maxd = md[mon] + (mon == 1 && leap(year));
    if (day < 1 || day > maxd || hour > 23 || minute > 59 || second > 59) return -1;
    int64_t offset = 0;
    if (n == 31) {
        char sign = s[26];
        int oh, om;
        if ((sign != '+' && sign != '-') || fixed_uint(s + 27, 2, &oh) || fixed_uint(s + 29, 2, &om) || oh > 23 ||
            om > 59)
            return -1;
        offset = (int64_t)(oh * 60 + om) * 60;
        if (sign == '-') offset = -offset;
    } else if (memcmp(s + 26, "GMT", 3) && (!allow_offset || memcmp(s + 26, "UTC", 3))) {
        return -1;
    }
    int64_t days = days_from_civil(year, mon + 1, day);
    int wd = (int)(((days % 7) + 11) % 7); /* 1970-01-01 was a Thursday (4) */
    if (memcmp(WD[wd], s, 3)) return -1;
    *out = days * 86400 + hour * 3600 + minute * 60 + second - offset;
    return 0;
}

#define MAX_ATTR_NS 4294967295999999999LL
#define NS_PER_SEC 1000000000LL

int du_parse_mtime(const char *value, int header, int64_t *ns) {
    const char *ws = header ? " \t" : " \t\r\n";
    while (*value && strchr(ws, *value)) value++;
    size_t n = strlen(value);
    while (n && strchr(ws, value[n - 1])) n--;
    if (!n) return -1;
    char s[64];
    if (n >= sizeof s) {
        /* long values are digits that overflow or not a date: refuse like Go does */
        return -1;
    }
    memcpy(s, value, n);
    s[n] = 0;
    long long maxsec = MAX_ATTR_NS / NS_PER_SEC;
    long long sec = 0, frac = 0;
    if (s[0] >= '0' && s[0] <= '9') {
        char *dot = header ? NULL : strchr(s, '.');
        size_t sn = dot ? (size_t)(dot - s) : n;
        if (dot) {
            const char *f = dot + 1;
            size_t fl = strlen(f);
            if (!fl || fl > 9) return -1;
            for (size_t i = 0; i < fl; i++) {
                if (f[i] < '0' || f[i] > '9') return -1;
                frac = frac * 10 + (f[i] - '0');
            }
            for (size_t i = fl; i < 9; i++) frac *= 10;
        }
        if (!sn) return -1;
        for (size_t i = 0; i < sn; i++) {
            if (s[i] < '0' || s[i] > '9') return -1;
            long long d = s[i] - '0';
            if (sec > maxsec / 10 || (sec == maxsec / 10 && d > maxsec % 10)) return -1;
            sec = sec * 10 + d;
        }
    } else {
        if (header) return -1;
        int64_t t;
        if (du_parse_imf(s, 1, &t)) return -1;
        sec = t;
    }
    if (sec < 0 || sec > maxsec || frac > MAX_ATTR_NS - sec * NS_PER_SEC) return -1;
    *ns = sec * NS_PER_SEC + frac;
    return 0;
}

const char *du_content_type(const char *name) {
    const char *dot = strrchr(name, '.');
    if (!dot || !dot[1]) return "application/octet-stream";
    static const struct { const char *ext, *type; } T[] = {
        {"txt", "text/plain"}, {"html", "text/html"}, {"htm", "text/html"}, {"pdf", "application/pdf"},
        {"json", "application/json"}, {"jpg", "image/jpeg"}, {"jpeg", "image/jpeg"}, {"png", "image/png"},
        {"gif", "image/gif"}, {"heic", "image/heic"}, {"webp", "image/webp"}, {"mp4", "video/mp4"},
        {"mov", "video/quicktime"}, {"mkv", "video/x-matroska"}, {"mp3", "audio/mpeg"}, {"m4a", "audio/mp4"},
        {"wav", "audio/wav"}, {"flac", "audio/flac"}, {"zip", "application/zip"}};
    for (size_t i = 0; i < sizeof T / sizeof T[0]; i++)
        if (!strcasecmp(dot + 1, T[i].ext)) return T[i].type;
    return "application/octet-stream";
}

int du_match_etag_list(const char *hdr, const char *tag, int weak_ok) {
    const char *s = hdr;
    while (*s == ' ' || *s == '\t') s++;
    size_t n = strlen(s);
    while (n && (s[n - 1] == ' ' || s[n - 1] == '\t')) n--;
    if (n == 1 && s[0] == '*') return 1;
    const char *end = s + n;
    int matched = 0;
    while (s < end) {
        while (s < end && (*s == ' ' || *s == '\t')) s++;
        if (s >= end) break;
        if (*s == ',') { s++; continue; }
        int weak = 0;
        if (end - s >= 2 && s[0] == 'W' && s[1] == '/') { weak = 1; s += 2; }
        if (s >= end || *s != '"') return 0;
        const char *q = memchr(s + 1, '"', (size_t)(end - s - 1));
        if (!q) return 0;
        size_t tl = (size_t)(q - s + 1);
        if ((weak_ok || !weak) && tag && *tag && strlen(tag) == tl && !memcmp(s, tag, tl)) matched = 1;
        s = q + 1;
        while (s < end && (*s == ' ' || *s == '\t')) s++;
        if (s < end) {
            if (*s != ',') return 0;
            s++;
        }
    }
    return matched;
}

const char *du_status_text(int st) {
    switch (st) {
    case 200: return "OK";
    case 201: return "Created";
    case 204: return "No Content";
    case 400: return "Bad Request";
    case 403: return "Forbidden";
    case 404: return "Not Found";
    case 405: return "Method Not Allowed";
    case 409: return "Conflict";
    case 412: return "Precondition Failed";
    case 413: return "Request Entity Too Large";
    case 415: return "Unsupported Media Type";
    case 423: return "Locked";
    case 424: return "Failed Dependency";
    case 500: return "Internal Server Error";
    case 502: return "Bad Gateway";
    case 503: return "Service Unavailable";
    case 507: return "Insufficient Storage";
    }
    return "";
}

int du_header(const ok_request *req, const char *name, char *out, size_t cap) {
    int r = ok_req_header(req, name, out, cap);
    if (r == OK_PARAM_OK) return 1;
    if (cap) out[0] = 0;
    return r == OK_PARAM_MISSING ? 0 : -1;
}
