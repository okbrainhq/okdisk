#define _DEFAULT_SOURCE 1
#define _DARWIN_C_SOURCE 1
#define _POSIX_C_SOURCE 200809L
#include "dav_internal.h"

#include <inttypes.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <time.h>

#define ALLOW "Allow: OPTIONS, PROPFIND, HEAD, GET\r\n"
#define TARGET_LIMIT 8192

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

/* Origin-form only. Split BEFORE decoding, and decode exactly once. Keep a
 * collection slash out of the storage key, but check its meaning after lookup. */
static int decode_target(const char *src, char path[TARGET_LIMIT + 1], int *trailing)
{
    size_t n = strnlen(src, TARGET_LIMIT + 1), w = 1, start = 1;
    if (n > TARGET_LIMIT) return 414;
    if (!n || src[0] != '/') return 400;
    path[0] = '/';
    size_t end = strcspn(src, "?");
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

static int read_item(nd_conn *c, const nd_request *req, const nd_item *item, int head)
{
    if (item->collection) return nd_begin(c, 403, NULL, 0, NULL);
    char tag[67], date[30], extra[320], content_range[100] = "";
    nd_dav_etag(item, tag); nd_dav_date(item->mtime, date);
    const char *match = nd_header(req,"If-Match"), *none = nd_header(req,"If-None-Match");
    const char *ims = nd_header(req,"If-Modified-Since"), *ius = nd_header(req,"If-Unmodified-Since");
    const char *range = nd_header(req,"Range"), *ir = nd_header(req,"If-Range");
    uint64_t start = 0, length = item->size;
    int status = 200;
    int64_t when;
    if ((match && !matches(match, tag, 0)) ||
        (!match && ius && date[0] && parse_date(ius, &when) && item->mtime > when)) status = 412;
    else if ((none && matches(none, tag, 1)) ||
        (!none && ims && date[0] && parse_date(ims, &when) && item->mtime <= when)) status = 304;
    /* Range is a GET modifier. A stored second-resolution mtime is not a
     * strong validator; honor If-Range only for the exact strong content tag. */
    else if (!head && range && (!ir || (tag[0] && equal_field(ir, tag)))) {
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

int nd_handle(nd_conn *c, const nd_request *req)
{
    char path[TARGET_LIMIT + 1];
    int options = !strcmp(req->method,"OPTIONS"), trailing = 0;
    if (!(options && !strcmp(req->target,"*"))) {
        int status = decode_target(req->target, path, &trailing);
        if (status) return nd_begin(c, status, NULL, 0, NULL);
    }
    if (options) return nd_begin(c, 200, NULL, 0, "DAV: 1\r\n" ALLOW);
    if (!strcmp(req->method,"PROPFIND")) return nd_dav_propfind(c, req, path, trailing);
    int head = !strcmp(req->method,"HEAD");
    if (!head && strcmp(req->method,"GET")) return nd_begin(c, 405, NULL, 0, ALLOW);
    nd_listing listing = {0};
    int status = nd_lookup(path, 0, &listing);
    if (status) return nd_begin(c, status, NULL, 0, NULL);
    int rc = trailing && !listing.self.collection ? nd_begin(c,404,NULL,0,NULL) :
             read_item(c, req, &listing.self, head);
    nd_free(&listing);
    return rc;
}
