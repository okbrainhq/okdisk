#define _DEFAULT_SOURCE 1
#define _DARWIN_C_SOURCE 1
#define _POSIX_C_SOURCE 200809L
#include "dav_internal.h"
#include "mutations.h"
#include "nd_meta.h"

#include <arpa/inet.h>
#include <inttypes.h>
#include <pthread.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <time.h>

#define READ_METHODS "Allow: OPTIONS, PROPFIND, HEAD, GET"
#define ALLOW_RO READ_METHODS "\r\n"
#define ALLOW_RW READ_METHODS ", PUT, DELETE, MKCOL, COPY, MOVE, LOCK, UNLOCK, PROPPATCH\r\n"

/* Shared by preflight, final mutation dispatch, and DAV If checks on reads.
 * Never held while receiving a body or while serving a read response. */
static pthread_mutex_t write_mutex = PTHREAD_MUTEX_INITIALIZER;

static int hex(unsigned char c)
{
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

/* Validate a decoded component: shortest-form Unicode scalar values which can
 * also be represented in XML 1.0. Never normalize/case-fold storage names. */
int nd_dav_segment(const char *s, size_t n)
{
    if (!n || n > 255 || (n == 1 && s[0] == '.') || (n == 2 && !memcmp(s,"..",2))) return 0;
    for (size_t i = 0; i < n;) {
        unsigned c = (unsigned char)s[i++];
        if (c < 0x80) {
            if (c < 32 || c == 127 || c == '/' || c == '\\') return 0;
            continue;
        }
        unsigned count, value, min;
        if (c >= 0xc2 && c <= 0xdf) { count = 1; value = c & 31; min = 128; }
        else if (c >= 0xe0 && c <= 0xef) { count = 2; value = c & 15; min = 2048; }
        else if (c >= 0xf0 && c <= 0xf4) { count = 3; value = c & 7; min = 65536; }
        else return 0;
        if (count > n - i) return 0;
        while (count--) {
            c = (unsigned char)s[i++];
            if ((c & 0xc0) != 0x80) return 0;
            value = (value << 6) | (c & 63);
        }
        if (value < min || value > 0x10ffff || (value >= 0xd800 && value <= 0xdfff) ||
            value == 0xfffe || value == 0xffff) return 0;
    }
    return 1;
}

static int raw_pchar(unsigned char c)
{
    return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
           (c && strchr("-._~!$&'()*+,;=:@", c)) || c >= 128;
}

/* Split BEFORE decoding, and decode exactly once. A collection slash is not
 * part of the storage key. An empty path is allowed only in an absolute URI. */
static int decode_target(const char *src, char path[ND_DAV_TARGET_LIMIT + 1], int *trailing)
{
    size_t n = strlen(src), w = 1, start = 1;
    size_t end = strcspn(src, "?");
    path[0] = '/';
    *trailing = end > 1 && src[end - 1] == '/';
    for (size_t i = 1; i < end; ++i) {
        unsigned char c = (unsigned char)src[i];
        if (c == '/') {
            if (!nd_dav_segment(path + start, w - start)) return 400;
            if (i + 1 < end) path[w++] = '/';
            start = w;
        } else {
            if (c == '%') {
                if (end - i < 3 || hex(src[i+1]) < 0 || hex(src[i+2]) < 0) return 400;
                c = (unsigned char)(hex(src[i+1])*16 + hex(src[i+2])); i += 2;
            } else if (!raw_pchar(c)) return 400;
            path[w++] = (char)c;
        }
    }
    if (end > 1 && !*trailing && !nd_dav_segment(path + start, w - start)) return 400;
    path[w] = 0;
    /* Query is not part of the key. Reject fragments and malformed escapes. */
    for (size_t i = end; i < n; ++i) {
        unsigned char c = (unsigned char)src[i];
        if (c == '%') {
            if (n - i < 3 || hex(src[i+1]) < 0 || hex(src[i+2]) < 0) return 400;
            i += 2;
        } else if (!raw_pchar(c) && c != '?' && c != '/') return 400;
    }
    return 0;
}

struct authority {
    const char *name;
    size_t len;
    struct in6_addr ipv6;
    int numeric_v6;
    unsigned port;
};

/* HTTP origin equality uses host spelling (case-insensitive), not DNS aliases;
 * compare IPv6 literals numerically and omitted ports as the HTTP default. */
static int parse_authority(const char *s, size_t n, unsigned default_port, struct authority *a)
{
    const char *end = s + n, *p;
    if (!n) return 0;
    a->port = default_port;
    if (*s == '[') {
        char literal[INET6_ADDRSTRLEN];
        p = memchr(s, ']', n);
        if (!p || (size_t)(p - s - 1) >= sizeof literal) return 0;
        size_t len = (size_t)(p - s - 1);
        memcpy(literal, s + 1, len); literal[len] = 0;
        if (inet_pton(AF_INET6, literal, &a->ipv6) != 1) return 0;
        a->numeric_v6 = 1;
        ++p;
    } else {
        for (p = s; p < end && *p != ':'; ++p) {
            unsigned char c = (unsigned char)*p;
            if (!((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
                  (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_')) return 0;
        }
        if (p == s) return 0;
        a->name = s; a->len = (size_t)(p - s);
    }
    if (p == end) return 1;
    if (*p++ != ':' || p == end) return 0;
    unsigned port = 0;
    for (; p < end; ++p) {
        if (*p < '0' || *p > '9') return 0;
        port = port * 10 + (unsigned)(*p - '0');
        if (port > 65535) return 0;
    }
    if (!port) return 0;
    a->port = port;
    return 1;
}

int nd_dav_path_from_uri(const nd_request *req, const char *uri,
                         char path[ND_DAV_TARGET_LIMIT + 1], int *trailing)
{
    if (!uri || !*uri) return 400;
    if (strnlen(uri, ND_DAV_TARGET_LIMIT + 1) > ND_DAV_TARGET_LIMIT) return 414;
    if (*uri == '/') return decode_target(uri, path, trailing);

    int tls = !strncasecmp(uri, "https://", 8);
    if (!tls && strncasecmp(uri, "http://", 7)) return 400;
    const char *name = uri + (tls ? 8 : 7), *tail = name + strcspn(name, "/?#");
    const char *host = nd_header(req, "Host");
    struct authority supplied = {0}, local = {0};
    if (*tail == '#' || !parse_authority(name, (size_t)(tail - name), tls ? 443 : 80, &supplied) ||
        !host || !parse_authority(host, strlen(host), 80, &local)) return 400;
    if (tls || supplied.port != local.port || supplied.numeric_v6 != local.numeric_v6 ||
        (supplied.numeric_v6 ? memcmp(&supplied.ipv6, &local.ipv6, sizeof local.ipv6) != 0 :
         (supplied.len != local.len || strncasecmp(supplied.name, local.name, local.len)))) return 502;
    return decode_target(tail, path, trailing);
}

void nd_dav_etag(const nd_item *item, char out[67])
{
    out[0] = 0;
    if (item->collection || !item->sha || strlen(item->sha) != 64) return;
    for (size_t i = 0; i < 64; ++i) if (hex(item->sha[i]) < 0) return;
    snprintf(out, 67, "\"%s\"", item->sha);
}

static const char *const weekdays[] = {"Sun","Mon","Tue","Wed","Thu","Fri","Sat"};
static const char *const months[] = {"Jan","Feb","Mar","Apr","May","Jun","Jul","Aug","Sep","Oct","Nov","Dec"};

void nd_dav_date(int64_t seconds, char out[30])
{
    time_t t = (time_t)seconds;
    struct tm tm;
    out[0] = 0;
    if (seconds == -1 || (int64_t)t != seconds || !gmtime_r(&t, &tm) ||
        tm.tm_year < -299 || tm.tm_year > 8099) return;
    snprintf(out, 30, "%s, %02d %s %04d %02d:%02d:%02d GMT", weekdays[tm.tm_wday],
             tm.tm_mday, months[tm.tm_mon], tm.tm_year + 1900, tm.tm_hour, tm.tm_min, tm.tm_sec);
}

const char *nd_dav_type(const nd_item *item)
{
    static const struct { const char *ext, *type; } types[] = {
        {"txt","text/plain"},{"html","text/html"},{"pdf","application/pdf"},{"json","application/json"},
        {"jpg","image/jpeg"},{"jpeg","image/jpeg"},{"png","image/png"},{"gif","image/gif"},
        {"heic","image/heic"},{"mp4","video/mp4"},{"mov","video/quicktime"},{"mp3","audio/mpeg"},
        {"m4a","audio/mp4"},{"wav","audio/wav"},{"zip","application/zip"}
    };
    const char *ext = item->name ? strrchr(item->name, '.') : NULL;
    if (ext) for (size_t i = 0; i < sizeof types / sizeof *types; ++i)
        if (!strcasecmp(ext + 1, types[i].ext)) return types[i].type;
    return "application/octet-stream";
}

static const char *ows(const char *s) { return s + strspn(s," \t"); }
static int equal_field(const char *field, const char *value)
{
    size_t n = strlen(value);
    field = ows(field);
    return !strncmp(field, value, n) && !*ows(field + n);
}

/* Parse tag tokens, not comma-split strings: quoted opaque tags may contain commas. */
static int matches(const char *s, const char *tag, int weak_ok)
{
    if (equal_field(s, "*")) return 1;
    int match = 0;
    while (*(s = ows(s))) {
        if (*s == ',') { ++s; continue; }
        int weak = !strncmp(s, "W/", 2);
        if (weak) s += 2;
        if (*s != '"') return 0;
        const char *end = strchr(s + 1, '"');
        if (!end) return 0;
        size_t n = (size_t)(++end - s);
        if ((weak_ok || !weak) && n == strlen(tag) && !memcmp(s, tag, n)) match = 1;
        s = ows(end);
        if (*s && *s++ != ',') return 0;
    }
    return match;
}

/* Locale-independent IMF-fixdate. Round-trip validation rejects normalized
 * impossible dates, incorrect weekdays and trailing junk. */
static int parse_date(const char *s, int64_t *out)
{
    struct tm tm = {0};
    char canonical[30], mon[4];
    s = ows(s);
    if (strlen(s) < 29 || sscanf(s + 5, "%2d %3s %4d %2d:%2d:%2d", &tm.tm_mday, mon,
        &tm.tm_year, &tm.tm_hour, &tm.tm_min, &tm.tm_sec) != 6) return 0;
    while (tm.tm_mon < 12 && strcmp(months[tm.tm_mon], mon)) ++tm.tm_mon;
    if (tm.tm_mon == 12) return 0;
    tm.tm_year -= 1900;
    *out = (int64_t)timegm(&tm);
    nd_dav_date(*out, canonical);
    return canonical[0] && equal_field(s, canonical);
}

/* Saturate decimal overflow: enormous starts are unsatisfiable, enormous
 * suffixes/end offsets cover up to EOF. Never wrap a byte offset. */
static int number(const char **p, uint64_t *out)
{
    const char *s = *p;
    uint64_t v = 0;
    if (*s < '0' || *s > '9') return 0;
    do {
        unsigned d = (unsigned)(*s++ - '0');
        v = v > (UINT64_MAX - d) / 10 ? UINT64_MAX : v * 10 + d;
    } while (*s >= '0' && *s <= '9');
    *p = s; *out = v; return 1;
}

/* 0: unknown unit (ignore), 206: one interval, 416: invalid/unsatisfiable. */
static int interval(const char *s, uint64_t size, uint64_t *start, uint64_t *len)
{
    s = ows(s);
    if (strncasecmp(s, "bytes=", 6)) return 0;
    s += 6;
    if (!size) return 416;
    uint64_t first, last = size - 1;
    if (*s == '-') {
        ++s;
        uint64_t suffix;
        if (!number(&s, &suffix) || !suffix) return 416;
        first = suffix >= size ? 0 : size - suffix;
    } else {
        if (!number(&s, &first) || first >= size || *s++ != '-') return 416;
        if (*s >= '0' && *s <= '9') {
            number(&s, &last);
            if (last < first) return 416;
            if (last >= size) last = size - 1;
        }
    }
    if (*ows(s)) return 416;
    *start = first; *len = last - first + 1; return 206;
}

int nd_dav_http_conditions(const nd_request *req, const nd_item *item, int cache_read)
{
    const char *match = nd_header(req,"If-Match"), *none = nd_header(req,"If-None-Match");
    const char *ius = match ? NULL : nd_header(req,"If-Unmodified-Since");
    const char *ims = cache_read && !none ? nd_header(req,"If-Modified-Since") : NULL;
    char tag[67] = "", date[30] = "";
    int64_t when;
    if (item && (match || none)) nd_dav_etag(item,tag);
    if (item && (ius || ims)) nd_dav_date(item->mtime,date);
    if (match && (!item || !matches(match,tag,0))) return 412;
    if (ius && date[0] && parse_date(ius,&when) && item->mtime > when) return 412;
    if (none && item && matches(none,tag,1)) return cache_read ? 304 : 412;
    if (ims && date[0] && parse_date(ims,&when) && item->mtime <= when) return 304;
    return 0;
}

static int read_item(nd_conn *c, const nd_request *req, const nd_item *item, int head)
{
    if (item->collection) return nd_begin(c, 403, NULL, 0, NULL);
    char tag[67], date[30], extra[320], content_range[100] = "";
    nd_dav_etag(item, tag); nd_dav_date(item->mtime, date);
    const char *range = nd_header(req,"Range"), *ir = nd_header(req,"If-Range");
    uint64_t start = 0, length = item->size;
    int status = nd_dav_http_conditions(req,item,1);
    if (!status) status = 200;
    /* Range is a GET modifier. A stored second-resolution mtime is not a
     * strong validator; honor If-Range only for the exact strong content tag. */
    if (status == 200 && !head && range && (!ir || (tag[0] && equal_field(ir, tag)))) {
        int code = interval(range, item->size, &start, &length);
        if (code) status = code;
        if (code == 206) snprintf(content_range, sizeof content_range,
            "Content-Range: bytes %"PRIu64"-%"PRIu64"/%"PRIu64"\r\n",start,start+(length-1),item->size);
        if (code == 416) snprintf(content_range, sizeof content_range,
            "Content-Range: bytes */%"PRIu64"\r\n",item->size);
    }
    snprintf(extra, sizeof extra, "Accept-Ranges: bytes\r\n%s%s%s%s%s%s%s",
             tag[0]?"ETag: ":"",tag,tag[0]?"\r\n":"", date[0]?"Last-Modified: ":"",date,
             date[0]?"\r\n":"",content_range);
    if (status == 304) return nd_begin(c, status, NULL, item->size, extra);
    if (status >= 400) return nd_begin(c, status, NULL, 0, extra);
    if (head) return nd_begin(c, status, nd_dav_type(item), length, extra);

    FILE *fp = NULL;
    int err = nd_open(item, status == 206, start, length, &fp);
    if (err) return nd_begin(c, err, NULL, 0, NULL);
    int rc = nd_begin(c, status, nd_dav_type(item), length, extra);
    unsigned char buf[32768];
    while (!rc && length) {
        size_t n = length > sizeof buf ? sizeof buf : (size_t)length;
        if (fread(buf, 1, n, fp) != n || nd_write(c, buf, n)) rc = -1;
        length -= n;
    }
    nd_close(fp);
    return rc;
}

enum method { OPTIONS, PROPFIND, HEAD, GET, LOCK, UNLOCK, PROPPATCH, PUT, DELETE, MKCOL, COPY, MOVE, UNKNOWN };
static const char *const methods[] = {
    "OPTIONS", "PROPFIND", "HEAD", "GET", "LOCK", "UNLOCK", "PROPPATCH",
    "PUT", "DELETE", "MKCOL", "COPY", "MOVE"
};

struct route {
    enum method method;
    char path[ND_DAV_TARGET_LIMIT + 1], dest[ND_DAV_TARGET_LIMIT + 1];
    int trailing, dest_trailing;
    const char *dst;
};

static int route_request(const nd_request *req, struct route *r)
{
    enum method m = OPTIONS;
    while (m != UNKNOWN && strcmp(req->method,methods[m])) ++m;
    r->method = m;
    r->trailing = r->dest_trailing = 0;
    r->dst = NULL;
    if (m == OPTIONS && !strcmp(req->target,"*")) { strcpy(r->path,"/"); return 0; }
    int status = nd_dav_path_from_uri(req,req->target,r->path,&r->trailing);
    if (status) return status == 502 ? 421 : status;
    if (m == UNKNOWN || (m >= LOCK && !nd_is_writable())) return 405;
    if (m >= PUT && !strchr(r->path + 1,'/')) return 403;
    if (m == COPY || m == MOVE) {
        status = nd_dav_path_from_uri(req,nd_header(req,"Destination"),r->dest,&r->dest_trailing);
        if (status) return status;
        const char *ds = strchr(r->dest + 1,'/'), *ss = strchr(r->path + 1,'/');
        if (!ds) return 403;
        if (ds - r->dest != ss - r->path || memcmp(r->dest,r->path,(size_t)(ss - r->path))) return 409;
        r->dst = r->dest;
    }
    if (m == PUT && r->trailing) return 409;
    return 0;
}

static int has_http_conditions(const nd_request *req)
{
    const char *ius;
    int64_t when;
    return nd_header(req,"If-Match") || nd_header(req,"If-None-Match") ||
           ((ius = nd_header(req,"If-Unmodified-Since")) && parse_date(ius,&when));
}

static int check_http(const nd_request *req, const struct route *r)
{
    /* A trailing slash must not alias a file on write. Otherwise leave
     * existence/type rules to the mutation peer unless a validator needs them. */
    if (!r->trailing && !r->dest_trailing && !has_http_conditions(req)) return 0;
    nd_listing list = {0};
    int status = nd_lookup(r->path,0,&list);
    if (status && status != 404) return status;
    if (status) {
        if (r->method < LOCK || (r->trailing && r->method == LOCK)) return 404;
        return nd_dav_http_conditions(req,NULL,0);
    }
    if (r->trailing && !list.self.collection) status = 404;
    else if (r->dest_trailing && !list.self.collection) status = 409;
    else status = nd_dav_http_conditions(req,&list.self,0);
    nd_free(&list);
    if (!status && r->dest_trailing) {
        nd_listing dest = {0};
        status = nd_lookup(r->dst,0,&dest);
        if (status == 404) return 0;
        if (!status) {
            status = dest.self.collection ? 0 : 409;
            nd_free(&dest);
        }
    }
    return status;
}

static int check_write(const nd_request *req, const struct route *r)
{
    if (!nd_is_writable()) return 405;
    int status = check_http(req,r);
    if (!status) status = nd_meta_check(req,r->path,r->dst);
    if (!status && !nd_is_writable()) status = 405;
    return status;
}

static int check_read_if(const nd_request *req, const struct route *r)
{
    if (!nd_header(req,"If")) return 0;
    /* The metadata hook evaluates If but never requires lock ownership for reads. */
    pthread_mutex_lock(&write_mutex);
    int status = nd_meta_check(req,r->path,NULL);
    pthread_mutex_unlock(&write_mutex);
    return status;
}

int nd_preflight(const nd_request *req)
{
    struct route r;
    int status = route_request(req,&r);
    if (status) return status;
    if (r.method < LOCK) {
        /* GET/HEAD have no body to admit; evaluate their HTTP validators with
         * their normal read response. PROPFIND may be waiting for 100. */
        if (r.method == PROPFIND && nd_header(req,"Expect") && has_http_conditions(req)) {
            status = check_http(req,&r);
            if (status) return status;
        }
        return check_read_if(req,&r);
    }
    pthread_mutex_lock(&write_mutex);
    status = check_write(req,&r);
    pthread_mutex_unlock(&write_mutex);
    return status;
}

static int reject(nd_conn *c, int status)
{
    return nd_begin(c,status,NULL,0,status == 405 ? (nd_is_writable() ? ALLOW_RW : ALLOW_RO) : NULL);
}

int nd_handle(nd_conn *c, const nd_request *req)
{
    struct route r;
    int status = route_request(req,&r);
    if (status) return reject(c,status);
    if (r.method >= LOCK) {
        pthread_mutex_lock(&write_mutex);
        status = check_write(req,&r);
        int rc = status ? reject(c,status) : r.method < PUT ? nd_meta_method(c,req,r.path) :
                                                            nd_mutate(c,req,r.path,r.dst);
        pthread_mutex_unlock(&write_mutex);
        return rc;
    }
    status = check_read_if(req,&r);
    if (status) return reject(c,status);
    if (r.method == OPTIONS) return nd_begin(c,200,NULL,0,nd_is_writable() ?
                                             "DAV: 1, 2\r\n" ALLOW_RW : "DAV: 1\r\n" ALLOW_RO);
    if (r.method == PROPFIND) return nd_dav_propfind(c,req,r.path,r.trailing);
    nd_listing listing = {0};
    status = nd_lookup(r.path,0,&listing);
    if (status) return reject(c,status);
    int rc = r.trailing && !listing.self.collection ? reject(c,404) :
             read_item(c,req,&listing.self,r.method == HEAD);
    nd_free(&listing);
    return rc;
}
