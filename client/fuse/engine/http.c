#include "http.h"

#include <CoreFoundation/CoreFoundation.h>
#include <errno.h>
#include <pthread.h>
#include <strings.h>
#include <objc/message.h>
#include <objc/runtime.h>
#include <arpa/inet.h>
#include <curl/curl.h>
#include <inttypes.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#define LIST_MAX (8 * 1024 * 1024)
#define ENTRY_MAX 32768

/* URL encoding, bounded collection, Browse JSON and strict Range validation
 * adapted from the earlier direct upstream transport; no bridge dependency. */
static pthread_once_t curl_once = PTHREAD_ONCE_INIT;
static CURLcode curl_init_status;
static void curl_init(void) { curl_init_status = curl_global_init(CURL_GLOBAL_DEFAULT); }

bool okfs_valid_name(const char *s)
{
    size_t n = strlen(s);
    if (!n || n > OKFS_NAME_MAX || !strcmp(s, ".") || !strcmp(s, "..")) return false;
    for (size_t i = 0; i < n; i++) {
        unsigned char c = (unsigned char)s[i];
        if (c < 32 || c == 127 || c == '/' || c == '\\') return false;
    }
    CFStringRef str = CFStringCreateWithBytes(NULL, (const UInt8 *)s, (CFIndex)n,
                                             kCFStringEncodingUTF8, false);
    if (!str) return false;
    CFRelease(str);
    return true;
}

int okfs_http_init(struct okfs_http *u, const char *ip, const char *port,
                   const char *dir, const char *path)
{
    unsigned char addr[16];
    bool ipv6 = inet_pton(AF_INET6, ip, addr) == 1;
    if (!ipv6 && inet_pton(AF_INET, ip, addr) != 1) return EINVAL;
    if (!*port || strspn(port, "0123456789") != strlen(port) || strlen(port) > 5)
        return EINVAL;
    unsigned long p = strtoul(port, NULL, 10);
    if (!p || p > 65535 || strlen(dir) != 32 || strspn(dir, "0123456789abcdef") != 32)
        return EINVAL;
    int used = snprintf(u->base, sizeof(u->base), ipv6 ? "http://[%s]:%lu/v1/dirs/%s" :
                        "http://%s:%lu/v1/dirs/%s", ip, p, dir);
    if (used < 0 || (size_t)used >= sizeof(u->base)) return EINVAL;

    if (*path == '/') path++;
    size_t n = strlen(path);
    if (n && path[n - 1] == '/') n--;
    if (n > OKFS_PATH_MAX || (n == 0 && *path) || *path == '-') return EINVAL;
    memcpy(u->root, path, n);
    u->root[n] = 0;
    memcpy(u->id, dir, sizeof(u->id));
    char copy[OKFS_PATH_MAX + 1];
    memcpy(copy, u->root, n + 1);
    char *tail = copy, *part;
    while (n && (part = strsep(&tail, "/"))) if (!okfs_valid_name(part)) return EINVAL;
    int rc = pthread_once(&curl_once, curl_init);
    if (rc) return rc;
    if (curl_init_status != CURLE_OK) return EIO;
    u->easy = curl_easy_init();
    return u->easy ? 0 : ENOMEM;
}

void okfs_http_cleanup(struct okfs_http *u) { curl_easy_cleanup(u->easy); }

static void url_for(struct okfs_http *u, const char *route, const char *path, char *url)
{
    static const char hex[] = "0123456789ABCDEF";
    char *out = stpcpy(stpcpy(url, u->base), route);
    bool bytes = !strcmp(route, "/files/");
    for (const unsigned char *p = (const unsigned char *)path; *p; p++) {
        unsigned char c = *p;
        if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
            (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' ||
            (bytes && c == '/')) *out++ = (char)c;
        else { *out++ = '%'; *out++ = hex[c >> 4]; *out++ = hex[c & 15]; }
    }
    *out = 0;
}

static CURL *request(struct okfs_http *u, const char *route, const char *path)
{
    char url[sizeof(u->base) + 32 + 3 * OKFS_PATH_MAX];
    url_for(u, route, path, url);
    CURL *curl = u->easy;
    curl_easy_reset(curl);
    if (curl_easy_setopt(curl, CURLOPT_URL, url) ||
        curl_easy_setopt(curl, CURLOPT_PROXY, "") ||
        curl_easy_setopt(curl, CURLOPT_FOLLOWLOCATION, 0L) ||
        curl_easy_setopt(curl, CURLOPT_FAILONERROR, 1L) ||
        curl_easy_setopt(curl, CURLOPT_NOSIGNAL, 1L) ||
        curl_easy_setopt(curl, CURLOPT_CONNECTTIMEOUT_MS, 2000L) ||
        curl_easy_setopt(curl, CURLOPT_TIMEOUT_MS, 8000L)) {
        return NULL;
    }
    return curl;
}

static int http_error(long status)
{
    switch (status) {
    case 401: case 403: return EACCES;
    case 404: case 410: return ENOENT;
    default: return EIO;
    }
}

struct buffer { unsigned char *p; size_t len, cap, limit; };

static size_t collect(char *src, size_t unit, size_t count, void *arg)
{
    struct buffer *b = arg;
    size_t n = unit * count;
    if (n > b->limit - b->len) return 0;
    if (b->len + n > b->cap) {
        size_t cap = b->cap ? b->cap : 1024;
        while (cap < b->len + n) cap *= 2;
        void *p = realloc(b->p, cap);
        if (!p) return 0;
        b->p = p;
        b->cap = cap;
    }
    if (n) memcpy(b->p + b->len, src, n);
    b->len += n;
    return n;
}

/* Foundation's JSON parser via the Objective-C runtime, keeping this file C.
 * NSData and the returned collection/scalar types are toll-free bridged. */
static bool is_type(CFTypeRef obj, CFTypeID type) { return obj && CFGetTypeID(obj) == type; }

static bool string(CFTypeRef obj, char *dst, size_t cap)
{
    if (!is_type(obj, CFStringGetTypeID())) return false;
    CFIndex chars = CFStringGetLength(obj), n = 0;
    if (CFStringGetBytes(obj, CFRangeMake(0, chars), kCFStringEncodingUTF8, 0,
                         false, (UInt8 *)dst, (CFIndex)cap - 1, &n) != chars ||
        memchr(dst, 0, (size_t)n)) return false;
    dst[n] = 0;
    return true;
}

static bool nonnegative_int(CFTypeRef obj, int64_t *n)
{
    return is_type(obj, CFNumberGetTypeID()) && !CFNumberIsFloatType(obj) &&
           CFNumberGetValue(obj, kCFNumberSInt64Type, n) && *n >= 0;
}

static bool parse_attr_time(CFTypeRef obj, uint32_t *sec, uint32_t *ns)
{
    int64_t t, n;
    if (!is_type(obj, CFDictionaryGetTypeID()) ||
        !nonnegative_int(CFDictionaryGetValue(obj, CFSTR("seconds")), &t) || t > UINT32_MAX ||
        !nonnegative_int(CFDictionaryGetValue(obj, CFSTR("nanoseconds")), &n) || n >= 1000000000)
        return false;
    *sec = (uint32_t)t;
    *ns = (uint32_t)n;
    return true;
}

static uint32_t modified(CFTypeRef obj, uint32_t *ns)
{
    int64_t n;
    if (nonnegative_int(obj, &n) && n <= UINT32_MAX)
        return (uint32_t)n;
    char iso[64];
    if (string(obj, iso, sizeof(iso))) {
        struct tm tm = {0};
        const char *p = strptime(iso, "%Y-%m-%dT%H:%M:%S", &tm);
        uint32_t fraction = 0;
        if (p && *p == '.') {
            const char *digits = ++p;
            uint32_t place = 100000000;
            while (*p >= '0' && *p <= '9') {
                fraction += (uint32_t)(*p++ - '0') * place;
                place /= 10;
            }
            if (p == digits) return 0;
        }
        if (p && (!strcmp(p, "Z") || !strcmp(p, "+00:00"))) {
            time_t t = timegm(&tm);
            if (t >= 0 && t <= UINT32_MAX) { *ns = fraction; return (uint32_t)t; }
        }
    }
    return 0;
}

static int compare_entries(const void *a, const void *b)
{
    return strcmp(((const struct okfs_entry *)a)->name, ((const struct okfs_entry *)b)->name);
}

void okfs_listing_free(struct okfs_listing *l)
{
    for (size_t i = 0; i < l->n; i++) free(l->v[i].name);
    free(l->v);
    *l = (struct okfs_listing){0};
}

static bool parse_listing(const struct buffer *b, const struct okfs_http *u,
                          const char *path, struct okfs_listing *l)
{
    bool ok = false;
    typedef id (*id_call)(id, SEL);
    typedef void (*void_call)(id, SEL);
    id pool = ((id_call)objc_msgSend)((id)objc_getClass("NSAutoreleasePool"), sel_registerName("new"));
    CFDataRef data = CFDataCreateWithBytesNoCopy(NULL, b->p, (CFIndex)b->len, kCFAllocatorNull);
    if (!data) goto done;
    typedef CFTypeRef (*json_call)(id, SEL, CFDataRef, unsigned long, void *);
    CFTypeRef doc = ((json_call)objc_msgSend)((id)objc_getClass("NSJSONSerialization"),
        sel_registerName("JSONObjectWithData:options:error:"), data, 0, NULL);
    if (!is_type(doc, CFDictionaryGetTypeID())) goto done;
    char reported_path[OKFS_PATH_MAX + 1], reported_id[33];
    if (!string(CFDictionaryGetValue(doc, CFSTR("path")), reported_path, sizeof(reported_path)) ||
        strcmp(path, reported_path) ||
        !string(CFDictionaryGetValue(doc, CFSTR("dir")), reported_id, sizeof(reported_id)) ||
        strcmp(u->id, reported_id)) goto done;
    CFTypeRef latest = CFDictionaryGetValue(doc, CFSTR("latest_unknown"));
    CFTypeRef head = CFDictionaryGetValue(doc, CFSTR("head_proven"));
    CFTypeRef index = CFDictionaryGetValue(doc, CFSTR("index_verified"));
    l->unverified = (latest && latest != kCFBooleanFalse) ||
                    (head && head != kCFBooleanTrue) || (index && index != kCFBooleanTrue);
    int64_t guarded_limit = 0;
    (void)nonnegative_int(CFDictionaryGetValue(doc, CFSTR("guarded_write_limit")), &guarded_limit);
    l->write_limit = (uint64_t)guarded_limit;
    int64_t head_generation = 0;
    (void)nonnegative_int(CFDictionaryGetValue(doc, CFSTR("generation")), &head_generation);
    l->generation = (uint64_t)head_generation;
    CFTypeRef values = CFDictionaryGetValue(doc, CFSTR("entries"));
    if (!is_type(values, CFArrayGetTypeID())) goto done;
    CFIndex n = CFArrayGetCount(values);
    if (n > ENTRY_MAX) goto done;
    if (!n) { ok = true; goto done; }
    l->v = calloc((size_t)n, sizeof(*l->v));
    if (!l->v) goto done;
    size_t len = strlen(path);
    for (CFIndex i = 0; i < n; i++) {
        CFTypeRef item = CFArrayGetValueAtIndex(values, i);
        char name[OKFS_NAME_MAX + 1], kind[16], reported[OKFS_PATH_MAX + 1];
        if (!is_type(item, CFDictionaryGetTypeID()) ||
            !string(CFDictionaryGetValue(item, CFSTR("name")), name, sizeof(name)) ||
            !okfs_valid_name(name) || (!len && *name == '-') ||
            !string(CFDictionaryGetValue(item, CFSTR("kind")), kind, sizeof(kind)) ||
            !string(CFDictionaryGetValue(item, CFSTR("path")), reported, sizeof(reported))) goto done;
        if (len ? (strncmp(reported, path, len) || reported[len] != '/' ||
                   strcmp(reported + len + 1, name)) : strcmp(reported, name)) goto done;
        struct okfs_meta m = {0};
        m.dir = !strcmp(kind, "folder");
        m.mode = m.dir ? 0700 : 0600;
        int64_t generation;
        CFTypeRef revision = CFDictionaryGetValue(item, CFSTR("generation"));
        if (nonnegative_int(revision, &generation)) {
            m.has_generation = generation > 0;
            m.generation = (uint64_t)generation;
        }
        m.mtime = modified(CFDictionaryGetValue(item, CFSTR("modified")), &m.mtime_ns);
        if (!m.dir) {
            int64_t size;
            if (strcmp(kind, "file") || !nonnegative_int(CFDictionaryGetValue(item, CFSTR("size")), &size))
                goto done;
            m.size = (uint64_t)size;
            if (!l->unverified && guarded_limit > 0) m.guarded_write_limit = (uint64_t)guarded_limit;
            /* Proof-aware servers must give the per-file revision in both
             * browse and the download. Legacy servers may only send the SHA. */
            m.require_generation = latest || head || index;
            if (m.has_generation) {
                /* v2 browse has a per-file revision, not a wall-clock mtime.
                 * Give VFS a stable change marker even on same-size replacement. */
                if (!m.mtime) {
                    m.mtime = (uint32_t)generation;
                    m.mtime_ns = (uint32_t)(((uint64_t)generation >> 32) % 1000000000);
                } else if (!m.mtime_ns) {
                    m.mtime_ns = (uint32_t)(generation % 1000000000);
                }
            } else if (revision || m.require_generation) m.unverified = true;
            if (!string(CFDictionaryGetValue(item, CFSTR("sha256")), m.sha, sizeof(m.sha)) ||
                strlen(m.sha) != 64 || strspn(m.sha, "0123456789abcdefABCDEF") != 64) m.sha[0] = 0;
        }
        m.ctime = m.mtime;
        m.ctime_ns = m.mtime_ns;
        CFTypeRef attrs = CFDictionaryGetValue(item, CFSTR("attrs"));
        if (attrs) {
            if (!is_type(attrs, CFDictionaryGetTypeID())) goto done;
            CFTypeRef mode = CFDictionaryGetValue(attrs, CFSTR("mode"));
            CFTypeRef atime = CFDictionaryGetValue(attrs, CFSTR("atime"));
            int64_t nmode;
            if (mode) {
                if (!nonnegative_int(mode, &nmode) || nmode > 0777) goto done;
                m.mode = (uint32_t)nmode & 0700U; /* no group/other access on the local export */
            }
            if (atime && !parse_attr_time(atime, &m.atime, &m.atime_ns)) goto done;
            if (!parse_attr_time(CFDictionaryGetValue(attrs, CFSTR("mtime")), &m.mtime, &m.mtime_ns) ||
                !parse_attr_time(CFDictionaryGetValue(attrs, CFSTR("ctime")), &m.ctime, &m.ctime_ns)) goto done;
            m.stored_times = true;
        }
        char *name_copy = strdup(name);
        if (!name_copy) goto done;
        l->v[l->n++] = (struct okfs_entry){name_copy, m};
    }
    qsort(l->v, l->n, sizeof(*l->v), compare_entries);
    for (size_t i = 1; i < l->n; i++) if (!strcmp(l->v[i - 1].name, l->v[i].name)) goto done;
    ok = true;
done:
    ((void_call)objc_msgSend)(pool, sel_registerName("drain"));
    if (data) CFRelease(data);
    if (!ok) okfs_listing_free(l);
    return ok;
}

int okfs_http_browse(struct okfs_http *u, const char *path, struct okfs_listing *l)
{
    *l = (struct okfs_listing){0};
    CURL *curl = request(u, "/browse?path=", path);
    if (!curl) return EIO;
    struct buffer b = {.limit = LIST_MAX};
    if (curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, collect) ||
        curl_easy_setopt(curl, CURLOPT_WRITEDATA, &b)) return EIO;
    CURLcode rc = curl_easy_perform(curl);
    long status = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    /* The canonical path was validated locally. On this API a Browse of a regular
     * file reports 400 instead of a dedicated not-directory status. */
    int err = status == 400 ? ENOTDIR : http_error(status);
    if (rc == CURLE_OK && status == 200 && b.len && parse_listing(&b, u, path, l)) err = 0;
    if (err == EIO) fprintf(stderr, "okdisk-fs: browse failed (HTTP %ld; %s)\n", status,
                           rc == CURLE_OK ? "unexpected response or invalid metadata" : curl_easy_strerror(rc));
    free(b.p);
    return err;
}

struct transfer {
    unsigned char *dst;
    size_t len, count;
    uint64_t offset, size;
    long status;
    const char *sha;
    char expected[96], expected_len[24], expected_generation[24];
    bool range, length, digest, generation, require_generation, accepted;
    const char *problem;
    bool stale;
};

static size_t headers(char *src, size_t unit, size_t count, void *arg)
{
    struct transfer *t = arg;
    size_t n = unit * count;
    if (n >= 5 && !memcmp(src, "HTTP/", 5)) {
        const char *sp = memchr(src, ' ', n);
        t->status = (sp && src + n - sp >= 4 && sp[1] >= '0' && sp[1] <= '9' &&
                     sp[2] >= '0' && sp[2] <= '9' && sp[3] >= '0' && sp[3] <= '9') ?
                    (sp[1] - '0') * 100 + (sp[2] - '0') * 10 + sp[3] - '0' : 0;
        t->stale = false;
        t->problem = NULL;
        t->range = t->length = t->digest = t->generation = t->accepted = false;
        return n;
    }
    if (t->accepted) return n; /* Ignore chunk trailers. */
    if ((n == 2 && !memcmp(src, "\r\n", 2)) || (n == 1 && *src == '\n')) {
        if (t->status == 200) t->problem = "upstream ignored Range";
        else if (t->status == 206) {
            if (!t->length) t->problem = "missing Content-Length";
            else if (t->status == 206 && !t->range) t->problem = "missing Content-Range";
            else if (!t->digest) t->problem = "missing whole-file X-Content-SHA256";
            else if (t->require_generation && !t->generation) t->problem = "missing X-OKDisk-Generation";
            else t->accepted = true;
        }
        return t->problem ? 0 : n;
    }
    const char *sep = memchr(src, ':', n);
    if (!sep) return n;
    const char *p = sep + 1, *end = src + n;
    while (p < end && (*p == ' ' || *p == '\t')) p++;
    while (end > p && strchr("\r\n \t", end[-1]) && end[-1]) end--;
    size_t key = (size_t)(sep - src), value = (size_t)(end - p);
    if (t->status != 200 && t->status != 206) return n;
    if (key == 14 && !strncasecmp(src, "Content-Length", key) &&
        (t->status == 206 || (!t->offset && t->count == t->size))) {
        if (t->length || value != strlen(t->expected_len) || memcmp(p, t->expected_len, value)) {
            t->problem = "unexpected Content-Length";
            return 0;
        }
        t->length = true;
    }
    if (key == 16 && !strncasecmp(src, "Content-Encoding", key) &&
        (value != 8 || strncasecmp(p, "identity", 8))) {
        t->problem = "unexpected Content-Encoding";
        return 0;
    }
    if (key == 13 && !strncasecmp(src, "Content-Range", key)) {
        if (t->range || value != strlen(t->expected) || strncasecmp(p, t->expected, value)) {
            t->problem = "unexpected Content-Range";
            return 0;
        }
        t->stale = false;
        t->problem = NULL;
        t->range = true;
    }
    if (key == sizeof("X-OKDisk-Latest-Unknown") - 1 &&
        !strncasecmp(src, "X-OKDisk-Latest-Unknown", key)) {
        t->problem = "upstream could not prove the latest file version";
        return 0;
    }
    if (*t->expected_generation && key == sizeof("X-OKDisk-Generation") - 1 &&
        !strncasecmp(src, "X-OKDisk-Generation", key)) {
        if (t->generation || value != strlen(t->expected_generation) ||
            memcmp(p, t->expected_generation, value)) {
            t->stale = true;
            t->problem = "unexpected X-OKDisk-Generation";
            return 0;
        }
        t->generation = true;
    }
    if (key == 16 && !strncasecmp(src, "X-Content-SHA256", key)) {
        if (t->digest || value != 64 || strncasecmp(p, t->sha, 64)) {
            t->stale = true;
            t->problem = "unexpected whole-file X-Content-SHA256";
            return 0;
        }
        t->digest = true;
    }
    return n;
}

static size_t consume(char *src, size_t unit, size_t count, void *arg)
{
    struct transfer *t = arg;
    size_t n = unit * count;
    if (!t->accepted || n > t->count - t->len) return 0;
    memcpy(t->dst + t->len, src, n);
    t->len += n;
    return n;
}

int okfs_http_read(struct okfs_http *u, const char *path, const struct okfs_meta *m,
               uint64_t offset, size_t count, void *dst)
{
    if (!count) return 0;
    if (!*m->sha || offset >= m->size || count > m->size - offset) return EIO;
    CURL *curl = request(u, "/files/", path);
    if (!curl) return EIO;
    struct transfer t = {.dst = dst, .count = count, .offset = offset, .size = m->size,
                         .sha = m->sha, .require_generation = m->require_generation};
    uint64_t end = offset + count - 1;
    char range[64];
    snprintf(range, sizeof(range), "%" PRIu64 "-%" PRIu64, offset, end);
    snprintf(t.expected, sizeof(t.expected), "bytes %s/%" PRIu64, range, m->size);
    snprintf(t.expected_len, sizeof(t.expected_len), "%zu", count);
    if (m->has_generation)
        snprintf(t.expected_generation, sizeof(t.expected_generation), "%" PRIu64, m->generation);
    if (curl_easy_setopt(curl, CURLOPT_RANGE, range) ||
        curl_easy_setopt(curl, CURLOPT_HEADERFUNCTION, headers) ||
        curl_easy_setopt(curl, CURLOPT_HEADERDATA, &t) ||
        curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, consume) ||
        curl_easy_setopt(curl, CURLOPT_WRITEDATA, &t)) {
        return EIO;
    }
    CURLcode rc = curl_easy_perform(curl);
    long status = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    if (rc == CURLE_OK && t.accepted && t.len == count) return 0;
    return t.stale || status == 404 || status == 410 || status == 416 ? ESTALE : http_error(status);
}

/* The response identifies the exact commit, without racing a second Browse. */
static int decode_reply(const struct buffer *b, long status, long expected, bool probe,
                        const char *path, const char *new_path, struct okfs_result *result,
                        bool with_payload, bool *uncertain)
{
    typedef id (*id_call)(id, SEL);
    typedef void (*void_call)(id, SEL);
    typedef CFTypeRef (*json_call)(id, SEL, CFDataRef, unsigned long, void *);
    id pool = ((id_call)objc_msgSend)((id)objc_getClass("NSAutoreleasePool"), sel_registerName("new"));
    CFDataRef data = b->len ? CFDataCreateWithBytesNoCopy(NULL, b->p, (CFIndex)b->len, kCFAllocatorNull) : NULL;
    CFTypeRef doc = data ? ((json_call)objc_msgSend)((id)objc_getClass("NSJSONSerialization"),
        sel_registerName("JSONObjectWithData:options:error:"), data, 0, NULL) : NULL;
    bool dict = is_type(doc, CFDictionaryGetTypeID());
    char code[48] = "";
    bool known_error = dict && string(CFDictionaryGetValue(doc, CFSTR("error")), code, sizeof(code)) && *code;
    int rc = EIO;
    if (status == expected && !probe && dict && !CFDictionaryGetValue(doc, CFSTR("error"))) {
        int64_t gen, size;
        char reported[OKFS_PATH_MAX + 1], kind[16];
        if (result && (!nonnegative_int(CFDictionaryGetValue(doc, CFSTR("generation")), &gen) || !gen))
            goto done;
        if (with_payload || new_path) {
            if (!string(CFDictionaryGetValue(doc, CFSTR("path")), reported, sizeof(reported)) ||
                strcmp(path, reported)) goto done;
        }
        if (with_payload) {
            if (!nonnegative_int(CFDictionaryGetValue(doc, CFSTR("size")), &size) ||
                !string(CFDictionaryGetValue(doc, CFSTR("sha256")), result->sha, sizeof(result->sha)) ||
                strlen(result->sha) != 64 || strspn(result->sha, "0123456789abcdefABCDEF") != 64) goto done;
            result->size = (uint64_t)size;
        }
        if (new_path) {
            if (!string(CFDictionaryGetValue(doc, CFSTR("new_path")), reported, sizeof(reported)) ||
                strcmp(new_path, reported) || !string(CFDictionaryGetValue(doc, CFSTR("kind")), kind, sizeof(kind)) ||
                (strcmp(kind, "file") && strcmp(kind, "folder"))) goto done;
            result->file = !strcmp(kind, "file");
        }
        if (result) result->generation = (uint64_t)gen;
        rc = 0;
    } else if (probe && status == 405 && known_error && !strcmp(code, "method_not_allowed")) rc = 0;
    else if (status == 401 || status == 403) rc = EACCES;
    else if (!strcmp(code, "not_empty")) rc = ENOTEMPTY;
    else if (!strcmp(code, "not_dir") || !strcmp(code, "not_directory")) rc = ENOTDIR;
    else if (!strcmp(code, "is_dir") || !strcmp(code, "is_directory")) rc = EISDIR;
    else if (!strcmp(code, "read_only")) rc = EROFS;
    else if (!strcmp(code, "exists")) rc = EEXIST;
    else if (status == 400) rc = EINVAL;
    else if (status == 404 || status == 410) rc = probe ? ENOTSUP : ENOENT;
    else if (status == 405 || status == 501) rc = ENOTSUP;
    else if (status == 412) rc = ESTALE;
    else if (status == 413) rc = EFBIG;
    else if (status == 507) rc = ENOSPC;
    else if (!strcmp(code, "busy")) rc = EAGAIN;
    /* Unrecognized server failures and malformed success cannot prove noncommit. */
    if (rc == EIO && !probe && (status < 400 || !known_error ||
        (strcmp(code, "replica_unavailable") && strcmp(code, "verification_failed") &&
         strcmp(code, "degraded") && strcmp(code, "conflict") && strcmp(code, "not_found"))))
        *uncertain = true;
done:
    if (rc == EIO && !probe && status < 400) *uncertain = true;
    ((void_call)objc_msgSend)(pool, sel_registerName("drain"));
    if (data) CFRelease(data);
    return rc;
}

int okfs_http_capacity(struct okfs_http *u, struct okfs_capacity *cap)
{
    CURL *curl = request(u, "/capacity", "");
    if (!curl) return EIO;
    struct buffer b = {.limit = 1024};
    if (curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, collect) ||
        curl_easy_setopt(curl, CURLOPT_WRITEDATA, &b)) return EIO;
    CURLcode rc = curl_easy_perform(curl);
    long status = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    int err = http_error(status);
    if (rc == CURLE_OK && status == 200 && b.len) {
        typedef id (*id_call)(id, SEL);
        typedef void (*void_call)(id, SEL);
        typedef CFTypeRef (*json_call)(id, SEL, CFDataRef, unsigned long, void *);
        id pool = ((id_call)objc_msgSend)((id)objc_getClass("NSAutoreleasePool"), sel_registerName("new"));
        CFDataRef data = CFDataCreateWithBytesNoCopy(NULL, b.p, (CFIndex)b.len, kCFAllocatorNull);
        CFTypeRef doc = data ? ((json_call)objc_msgSend)((id)objc_getClass("NSJSONSerialization"),
            sel_registerName("JSONObjectWithData:options:error:"), data, 0, NULL) : NULL;
        const CFStringRef keys[] = {CFSTR("total_bytes"), CFSTR("free_bytes"), CFSTR("available_bytes"),
                                    CFSTR("total_files"), CFSTR("free_files"), CFSTR("available_files")};
        int64_t v[6];
        bool valid = is_type(doc, CFDictionaryGetTypeID());
        for (size_t i = 0; valid && i < 6; i++) valid = nonnegative_int(CFDictionaryGetValue(doc, keys[i]), &v[i]);
        if (valid && v[2] <= v[1] && v[1] <= v[0] && v[5] <= v[4] && v[4] <= v[3]) {
            *cap = (struct okfs_capacity){v[0], v[1], v[2], v[3], v[4], v[5]};
            err = 0;
        }
        ((void_call)objc_msgSend)(pool, sel_registerName("drain"));
        if (data) CFRelease(data);
    }
    free(b.p);
    return err;
}

static const char binary_type[] = "Content-Type: application/octet-stream";
static const char json_type[] = "Content-Type: application/json";

/* Never retry a mutation on a reused connection. Transport loss after a
 * request is sent leaves the result uncertain, even if no 2xx was received. */
static int mutate(struct okfs_http *u, const char *route, const char *path, const char *method,
                  const char *type, const void *body, size_t n, const char *extra,
                  const char *extra2, long expected, const char *reported_path,
                  const char *new_path, struct okfs_result *result, bool payload)
{
    bool probe = !strcmp(method, "GET");
    CURL *curl = request(u, route, path);
    if (!curl) return EIO;
    struct curl_slist *list = NULL;
    struct buffer b = {.limit = 16384};
    int err = EIO;
    const char *fields[] = {type, extra, extra2, "Expect:"};
    for (size_t i = 0; i < sizeof(fields) / sizeof(*fields); ++i) {
        if (!fields[i]) continue;
        struct curl_slist *next = curl_slist_append(list, fields[i]);
        if (!next) { err = ENOMEM; goto done; }
        list = next;
    }
    if (curl_easy_setopt(curl, CURLOPT_FAILONERROR, 0L) ||
        curl_easy_setopt(curl, CURLOPT_HTTPHEADER, list) ||
        curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, collect) ||
        curl_easy_setopt(curl, CURLOPT_WRITEDATA, &b) ||
        curl_easy_setopt(curl, CURLOPT_TIMEOUT_MS, 30000L) ||
        (!probe && (curl_easy_setopt(curl, CURLOPT_FRESH_CONNECT, 1L) ||
                    curl_easy_setopt(curl, CURLOPT_FORBID_REUSE, 1L)))) goto done;
    if (type && (curl_easy_setopt(curl, CURLOPT_POSTFIELDSIZE_LARGE, (curl_off_t)n) ||
                 curl_easy_setopt(curl, CURLOPT_POSTFIELDS, body))) goto done;
    if (curl_easy_setopt(curl, CURLOPT_CUSTOMREQUEST, method)) goto done;
    CURLcode rc = curl_easy_perform(curl);
    if (rc != CURLE_OK) {
        if (!probe && rc != CURLE_COULDNT_CONNECT) u->uncertain = true;
        goto done;
    }
    long status = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    err = decode_reply(&b, status, expected, probe, reported_path, new_path, result, payload, &u->uncertain);
done:
    curl_slist_free_all(list);
    free(b.p);
    return err;
}

static int require_attrs(struct okfs_http *u)
{
    if (u->attrs_supported) return 0;
    int rc = mutate(u, "/attrs", "", "GET", NULL, NULL, 0, NULL, NULL, 405, NULL, NULL, NULL, false);
    if (!rc) u->attrs_supported = true;
    return rc;
}

int okfs_http_create(struct okfs_http *u, const char *path, const char *attrs, struct okfs_result *out)
{
    int rc = require_attrs(u); /* older PUT could ignore If-None-Match */
    if (rc) return rc;
    char field[80];
    snprintf(field, sizeof(field), "X-OKDisk-Attrs: %s", attrs);
    rc = mutate(u, "/files/", path, "PUT", binary_type, "", 0,
                "If-None-Match: *", field, 201, path, NULL, out, true);
    if (!rc && (out->size || strcmp(out->sha, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"))) {
        u->uncertain = true;
        return EIO;
    }
    return rc == ESTALE ? EEXIST : rc;
}

int okfs_http_write(struct okfs_http *u, const char *path, uint64_t offset, const void *body,
                    size_t n, uint64_t generation, uint64_t expected_size, struct okfs_result *out)
{
    char field[96];
    snprintf(field, sizeof(field), "X-OKDisk-Offset-If-Generation: %" PRIu64 ":%" PRIu64, offset, generation);
    int rc = mutate(u, "/files/", path, "PATCH", binary_type, body, n, field, NULL, 200, path, NULL, out, true);
    if (!rc && (out->generation <= generation || out->size != expected_size)) {
        u->uncertain = true;
        return EIO;
    }
    return rc;
}

int okfs_http_unlink(struct okfs_http *u, const char *path)
{
    return mutate(u, "/files/", path, "DELETE", NULL, NULL, 0, NULL, NULL, 200, path, NULL, NULL, false);
}

static char *quote_path(char *out, const char *path)
{
    *out++ = '"';
    for (; *path; ++path) {
        if (*path == '"' || *path == '\\') *out++ = '\\';
        *out++ = *path;
    }
    *out++ = '"';
    return out;
}

int okfs_http_folder(struct okfs_http *u, const char *path, bool create, const char *attrs)
{
    if (create) {
        int rc = require_attrs(u);
        if (rc) return rc;
    }
    char json[2 * OKFS_PATH_MAX + 96];
    char *end = quote_path(stpcpy(json, "{\"path\":"), path);
    if (create) end += sprintf(end, ",\"attrs\":\"%s\"", attrs);
    *end++ = '}';
    return mutate(u, create ? "/folders" : "/rmdir", "", "POST", json_type, json,
                  (size_t)(end - json), NULL, NULL, create ? 201 : 200, path, NULL, NULL, false);
}

int okfs_http_attrs(struct okfs_http *u, const char *path, bool dir, const char *attrs, bool resize,
                    uint64_t size, uint64_t generation, struct okfs_result *out)
{
    int rc = require_attrs(u);
    if (rc) return rc;
    char json[2 * OKFS_PATH_MAX + 192];
    char *end = quote_path(stpcpy(json, "{\"path\":"), path);
    end += sprintf(end, ",\"kind\":\"%s\",\"generation\":%" PRIu64, dir ? "folder" : "file", generation);
    if (attrs) end += sprintf(end, ",\"attrs\":\"%s\"", attrs);
    if (resize) end += sprintf(end, ",\"size\":%" PRIu64, size);
    *end++ = '}';
    rc = mutate(u, "/attrs", "", "POST", json_type, json,
                (size_t)(end - json), NULL, NULL, 200, path, NULL, out, resize);
    if (!rc && (out->generation < generation || (resize && out->size != size))) {
        u->uncertain = true;
        return EIO;
    }
    return rc;
}

int okfs_http_move(struct okfs_http *u, const char *from, const char *to, struct okfs_result *out)
{
    char json[4 * OKFS_PATH_MAX + 32];
    char *end = quote_path(stpcpy(json, "{\"path\":"), from);
    end = quote_path(stpcpy(end, ",\"new_path\":"), to);
    *end++ = '}';
    return mutate(u, "/move", "", "POST", json_type, json, (size_t)(end - json),
                  NULL, NULL, 200, from, to, out, false);
}
